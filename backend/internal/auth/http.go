package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// CookieConfig controls how the refresh token is handed to browsers.
type CookieConfig struct {
	Name     string
	Path     string
	Secure   bool // true in production (HTTPS only)
	SameSite http.SameSite
}

// DefaultCookieConfig is HttpOnly + Secure + Lax: unreadable from JS, not sent
// on cross-site POSTs, and still works for top-level navigation.
func DefaultCookieConfig(secure bool) CookieConfig {
	return CookieConfig{Name: "tr_refresh", Path: "/api/v1/auth", Secure: secure, SameSite: http.SameSiteLaxMode}
}

// ResetMailer delivers the password-reset link. It is an interface here so the
// auth package keeps no dependency on the SMTP stack; nil means reset requests
// are accepted but no mail is sent (a bare development run).
type ResetMailer interface {
	SendPasswordReset(ctx context.Context, to, fullName, link string) error
}

// Handlers exposes the auth service over HTTP.
type Handlers struct {
	Svc    *Service
	Cookie CookieConfig
	// Mail sends the reset link; BaseURL is the public site the link points at.
	Mail    ResetMailer
	BaseURL string
	Log     *slog.Logger
}

type ctxKey string

const userKey ctxKey = "auth.user"

// UserFrom returns the authenticated user stored by RequireAuth.
func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey).(User)
	return u, ok
}

// Mount registers the auth routes on the given router.
func (h *Handlers) Mount(r chi.Router) {
	r.Post("/register", h.handleRegister)
	r.Post("/login", h.handleLogin)
	r.Post("/refresh", h.handleRefresh)
	r.Post("/logout", h.handleLogout)
	// Reset is unauthenticated by definition: the whole point is that the
	// person cannot sign in.
	r.Post("/forgot-password", h.handleForgotPassword)
	r.Post("/reset-password", h.handleResetPassword)

	r.Group(func(r chi.Router) {
		r.Use(h.RequireAuth)
		r.Get("/me", h.handleMe)
		r.Post("/logout-all", h.handleLogoutAll)
	})
}

// ---------------------------------------------------------------------------
// handlers
// ---------------------------------------------------------------------------

type registerRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	FullName string `json:"full_name"`
}

func (h *Handlers) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	user, err := h.Svc.Register(r.Context(), req.Email, req.Password, req.FullName)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": user.ID, "email": user.Email, "role": user.Role,
		"message": "registered — check your email to verify",
	})
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (h *Handlers) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	pair, err := h.Svc.Login(r.Context(), req.Email, req.Password, h.meta(r))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	h.setRefreshCookie(w, pair.RefreshToken, pair.RefreshExp)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": pair.AccessToken,
		"token_type":   pair.TokenType,
		"expires_in":   pair.ExpiresIn,
		"user":         userView(pair.User),
	})
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

func (h *Handlers) handleRefresh(w http.ResponseWriter, r *http.Request) {
	token := h.refreshFromRequest(r)
	var req refreshRequest
	_ = decodeJSON(w, r, &req) // body is optional when the cookie is used
	if token == "" {
		token = req.RefreshToken
	}

	pair, err := h.Svc.Refresh(r.Context(), token, h.meta(r))
	if err != nil {
		h.clearRefreshCookie(w)
		writeAuthError(w, err)
		return
	}
	h.setRefreshCookie(w, pair.RefreshToken, pair.RefreshExp)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": pair.AccessToken,
		"token_type":   pair.TokenType,
		"expires_in":   pair.ExpiresIn,
		"user":         userView(pair.User),
	})
}

type forgotPasswordRequest struct {
	Email string `json:"email"`
}

// handleForgotPassword always answers 202 with the same body, whether or not the
// address exists. Anything else turns this endpoint into a membership oracle.
func (h *Handlers) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req forgotPasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	token, err := h.Svc.RequestPasswordReset(r.Context(), req.Email, h.meta(r).IP)
	if err != nil {
		// A store failure is real (the mail will never arrive); say so, but only
		// after the token was attempted, so nothing about the account leaks.
		writeAuthError(w, err)
		return
	}
	if token != "" && h.Mail != nil {
		link := strings.TrimRight(h.BaseURL, "/") + "/reset-password?token=" + token
		if err := h.Mail.SendPasswordReset(r.Context(), normalizeEmail(req.Email), "", link); err != nil {
			// Never let a mail failure tell the caller the address exists.
			h.logMailFailure(err)
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]string{
		"status":  "accepted",
		"message": "if that address has an account, a reset link is on its way",
	})
}

type resetPasswordRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

func (h *Handlers) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var req resetPasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	user, err := h.Svc.ResetPassword(r.Context(), req.Token, req.Password)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	// The old refresh cookie is dead now (ResetPassword revoked every session),
	// so clear it rather than leaving the browser holding a token that 401s.
	h.clearRefreshCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "password_changed",
		"message": "your password has been changed — sign in with the new one",
		"user":    userView(user),
	})
}

// logMailFailure keeps a mail problem out of the response body while still
// making it visible to an operator.
func (h *Handlers) logMailFailure(err error) {
	if h.Log != nil {
		h.Log.Warn("password reset mail failed", "err", err)
	}
}

func (h *Handlers) handleLogout(w http.ResponseWriter, r *http.Request) {
	token := h.refreshFromRequest(r)
	var req refreshRequest
	_ = decodeJSON(w, r, &req)
	if token == "" {
		token = req.RefreshToken
	}
	_ = h.Svc.Logout(r.Context(), token)
	h.clearRefreshCookie(w)
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged out"})
}

func (h *Handlers) handleMe(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	writeJSON(w, http.StatusOK, userView(user))
}

func (h *Handlers) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	if err := h.Svc.LogoutAll(r.Context(), user.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not revoke sessions")
		return
	}
	h.clearRefreshCookie(w)
	writeJSON(w, http.StatusOK, map[string]string{"status": "all sessions revoked"})
}

// ---------------------------------------------------------------------------
// middleware
// ---------------------------------------------------------------------------

// RequireAuth accepts a Bearer access token and loads the user.
func (h *Handlers) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := bearerToken(r)
		if raw == "" {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "missing bearer token")
			return
		}
		user, _, err := h.Svc.Authenticate(r.Context(), raw)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "invalid or expired token")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey, user)))
	})
}

// RequireRole gates a route on the user's role. Admin implies reviewer.
func RequireRole(roles ...string) func(http.Handler) http.Handler {
	allowed := make(map[string]bool, len(roles)+1)
	for _, r := range roles {
		allowed[r] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, ok := UserFrom(r.Context())
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
				return
			}
			if allowed[user.Role] || (user.Role == "admin" && allowed["reviewer"]) {
				next.ServeHTTP(w, r)
				return
			}
			writeError(w, http.StatusForbidden, "forbidden", "insufficient role")
		})
	}
}

// RequireCSRF implements double-submit cookie protection for cookie-authenticated
// state-changing requests. The cookie is readable by our own JS (not HttpOnly);
// a cross-site attacker can trigger the request but cannot read the value.
func RequireCSRF(cookieName string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				next.ServeHTTP(w, r)
				return
			}
			cookie, err := r.Cookie(cookieName)
			if err != nil || cookie.Value == "" {
				// No session cookie yet (first login) — nothing to protect.
				next.ServeHTTP(w, r)
				return
			}
			header := r.Header.Get("X-CSRF-Token")
			if subtle.ConstantTimeCompare([]byte(header), []byte(cookie.Value)) != 1 {
				writeError(w, http.StatusForbidden, "csrf", "missing or invalid CSRF token")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func (h *Handlers) meta(r *http.Request) Meta {
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	return Meta{UserAgent: truncate(r.UserAgent(), 255), IP: ip}
}

func (h *Handlers) refreshFromRequest(r *http.Request) string {
	if c, err := r.Cookie(h.Cookie.Name); err == nil {
		return c.Value
	}
	return ""
}

func (h *Handlers) setRefreshCookie(w http.ResponseWriter, value string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     h.Cookie.Name,
		Value:    value,
		Path:     h.Cookie.Path,
		Expires:  expires,
		HttpOnly: true,
		Secure:   h.Cookie.Secure,
		SameSite: h.Cookie.SameSite,
	})
}

func (h *Handlers) clearRefreshCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     h.Cookie.Name,
		Value:    "",
		Path:     h.Cookie.Path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.Cookie.Secure,
		SameSite: h.Cookie.SameSite,
	})
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func userView(u User) map[string]any {
	return map[string]any{
		"id": u.ID, "email": u.Email, "full_name": u.FullName, "role": u.Role,
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("malformed JSON body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, map[string]string{"error": kind, "message": msg})
}

// writeAuthError maps domain errors to status codes in one place, so no
// handler can accidentally return 500 for a wrong password.
func writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidCredentials):
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
	case errors.Is(err, ErrUnauthenticated):
		writeError(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
	case errors.Is(err, ErrTokenReuse):
		writeError(w, http.StatusUnauthorized, "token_reuse", "session revoked — please sign in again")
	case errors.Is(err, ErrTokenExpired):
		writeError(w, http.StatusUnauthorized, "token_expired", "session expired — please sign in again")
	case errors.Is(err, ErrTokenInvalid):
		writeError(w, http.StatusUnauthorized, "token_invalid", "invalid session token")
	case errors.Is(err, ErrAccountDisabled):
		writeError(w, http.StatusForbidden, "account_disabled", "this account is disabled")
	case errors.Is(err, ErrTooManyAttempts):
		writeError(w, http.StatusTooManyRequests, "too_many_attempts", "too many attempts — try again in 15 minutes")
	case errors.Is(err, ErrEmailTaken):
		writeError(w, http.StatusConflict, "email_taken", "that email is already registered")
	case errors.Is(err, ErrWeakPassword):
		writeError(w, http.StatusBadRequest, "weak_password", err.Error())
	case errors.Is(err, ErrBadResetToken):
		writeError(w, http.StatusBadRequest, "invalid_reset_token", "this reset link is invalid or has expired")
	case errors.Is(err, ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "insufficient role")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "something went wrong")
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
