package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// User is the minimal identity the auth layer needs.
type User struct {
	ID           string
	Email        string
	PasswordHash string
	FullName     string
	Role         string
	IsActive     bool
}

// RefreshToken is a stored (hashed) refresh token row.
type RefreshToken struct {
	ID        string
	UserID    string
	TokenHash string
	ExpiresAt time.Time
	RevokedAt *time.Time
}

// Store is the persistence contract. The Postgres implementation lives in
// store_pg.go; tests use an in-memory fake.
type Store interface {
	CreateUser(ctx context.Context, email, passwordHash, fullName string) (User, error)
	UserByEmail(ctx context.Context, email string) (User, error)
	UserByID(ctx context.Context, id string) (User, error)
	UpdatePasswordHash(ctx context.Context, userID, hash string) error
	MarkLogin(ctx context.Context, userID string) error

	StoreRefreshToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time, userAgent, ip string) (string, error)
	RefreshTokenByHash(ctx context.Context, tokenHash string) (RefreshToken, error)
	RevokeRefreshToken(ctx context.Context, id string, replacedBy *string) error
	RevokeAllForUser(ctx context.Context, userID string) error

	RecordAttempt(ctx context.Context, email, ip, action string, succeeded bool) error
	RecentFailures(ctx context.Context, email, ip string, since time.Time) (int, error)

	// Password reset. Consume must be atomic: two clicks on the same link, or
	// one attacker racing the owner, must leave exactly one winner.
	CreatePasswordResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time, ip string) error
	ConsumePasswordResetToken(ctx context.Context, tokenHash string, now time.Time) (string, error)
	InvalidatePasswordResetTokens(ctx context.Context, userID string) error
}

// Meta is request context carried onto the session row.
type Meta struct {
	UserAgent string
	IP        string
}

// TokenPair is what a successful login or refresh returns.
type TokenPair struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type"`
	ExpiresIn    int       `json:"expires_in"`
	RefreshExp   time.Time `json:"refresh_expires_at"`
	User         User      `json:"-"`
}

// Config is the auth service configuration.
type Config struct {
	Params        Argon2Params
	RefreshTTL    time.Duration
	MaxFailures   int
	FailureWindow time.Duration
	Issuer        *TokenIssuer
}

// Service implements registration, login, refresh rotation and logout.
type Service struct {
	store Store
	cfg   Config
	now   func() time.Time
	rand  randFn
}

// NewService wires a service and applies safe defaults.
func NewService(store Store, cfg Config) *Service {
	if cfg.Params == (Argon2Params{}) {
		cfg.Params = DefaultArgon2Params()
	}
	if cfg.RefreshTTL == 0 {
		cfg.RefreshTTL = 720 * time.Hour
	}
	if cfg.MaxFailures == 0 {
		cfg.MaxFailures = 5
	}
	if cfg.FailureWindow == 0 {
		cfg.FailureWindow = 15 * time.Minute
	}
	return &Service{store: store, cfg: cfg, now: time.Now, rand: cryptoRandFill}
}

// Register creates a user with an argon2id hash. It does not auto-login.
func (s *Service) Register(ctx context.Context, email, password, fullName string) (User, error) {
	email = normalizeEmail(email)
	if !strings.Contains(email, "@") || len(email) < 5 {
		return User{}, fmt.Errorf("%w: email looks invalid", ErrWeakPassword)
	}
	hash, err := HashPassword(password, s.cfg.Params, s.rand)
	if err != nil {
		return User{}, err
	}
	return s.store.CreateUser(ctx, email, hash, strings.TrimSpace(fullName))
}

// ResetTokenTTL is how long a reset link stays usable. Short enough that a
// leaked mailbox archive is not a permanent key, long enough that a person who
// checks their mail after lunch can still use it.
const ResetTokenTTL = 30 * time.Minute

// RequestPasswordReset issues a single-use reset token for the address.
//
// The return values are deliberately uninformative: an unknown address returns
// an empty token and no error, so the endpoint cannot be used to discover which
// emails have accounts. Only the caller that can actually see the mailbox
// learns the difference.
func (s *Service) RequestPasswordReset(ctx context.Context, email, ip string) (string, error) {
	email = normalizeEmail(email)
	if email == "" {
		return "", ErrInvalidCredentials
	}
	user, err := s.store.UserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			return "", nil
		}
		return "", err
	}
	if !user.IsActive {
		return "", nil
	}

	// Requesting a new link retires the previous one. Two live links for one
	// account is two chances for an old mail to be the one that works.
	if err := s.store.InvalidatePasswordResetTokens(ctx, user.ID); err != nil {
		return "", err
	}

	raw, err := s.newRawToken()
	if err != nil {
		return "", err
	}
	if err := s.store.CreatePasswordResetToken(ctx, user.ID, hashToken(raw),
		s.now().Add(ResetTokenTTL), ip); err != nil {
		return "", err
	}
	_ = s.store.RecordAttempt(ctx, email, ip, "reset_request", true)
	return raw, nil
}

// ResetPassword consumes a reset token and sets the new password.
//
// Single use is enforced by the store's atomic consume, not by a read-then-write
// here: two concurrent submissions must not both succeed.
func (s *Service) ResetPassword(ctx context.Context, token, password string) (User, error) {
	if strings.TrimSpace(token) == "" {
		return User{}, ErrBadResetToken
	}
	// The new password is hashed before the token is spent. A user who types
	// "short" must get the policy error and keep the link: burning the one
	// chance on a validation failure leaves them locked out of their own
	// recovery.
	hash, err := HashPassword(password, s.cfg.Params, s.rand)
	if err != nil {
		return User{}, err
	}

	userID, err := s.store.ConsumePasswordResetToken(ctx, hashToken(token), s.now())
	if err != nil {
		if errors.Is(err, ErrBadResetToken) {
			return User{}, ErrBadResetToken
		}
		return User{}, err
	}
	if err := s.store.UpdatePasswordHash(ctx, userID, hash); err != nil {
		return User{}, err
	}
	// A password change must not leave old sessions alive: a reset is often the
	// response to somebody else having the old one.
	if err := s.store.RevokeAllForUser(ctx, userID); err != nil {
		return User{}, err
	}
	return s.store.UserByID(ctx, userID)
}

// newRawToken returns 32 random bytes, hex encoded: long enough that guessing is
// hopeless, and URL-safe without escaping.
func (s *Service) newRawToken() (string, error) {
	b := make([]byte, 32)
	if err := s.rand(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// SetPassword replaces a user's password hash. It is the primitive behind the
// password-reset flow and behind cmd/setpassword, which is how an operator
// account is recovered when mail delivery is broken.
//
// It also revokes every refresh token for the user: a password change must not
// leave old sessions alive.
func (s *Service) SetPassword(ctx context.Context, userID, password string) error {
	hash, err := HashPassword(password, s.cfg.Params, s.rand)
	if err != nil {
		return err
	}
	if err := s.store.UpdatePasswordHash(ctx, userID, hash); err != nil {
		return err
	}
	return s.store.RevokeAllForUser(ctx, userID)
}

// Login verifies credentials and issues a token pair. Every failure mode
// collapses into ErrInvalidCredentials so the endpoint cannot be used to
// enumerate registered emails — except when throttled, which is explicit.
func (s *Service) Login(ctx context.Context, email, password string, meta Meta) (TokenPair, error) {
	email = normalizeEmail(email)

	if err := s.checkThrottle(ctx, email, meta.IP); err != nil {
		return TokenPair{}, err
	}

	user, err := s.store.UserByEmail(ctx, email)
	if err != nil {
		// Time-equalising: hash anyway so a missing user and a wrong password
		// take a comparable amount of work.
		_, _ = VerifyPassword(password, dummyHash)
		_ = s.store.RecordAttempt(ctx, email, meta.IP, "login", false)
		return TokenPair{}, ErrInvalidCredentials
	}

	ok, err := VerifyPassword(password, user.PasswordHash)
	if err != nil || !ok {
		_ = s.store.RecordAttempt(ctx, email, meta.IP, "login", false)
		return TokenPair{}, ErrInvalidCredentials
	}
	if !user.IsActive {
		return TokenPair{}, ErrAccountDisabled
	}

	// Opportunistic rehash when the cost policy has been raised.
	if NeedsRehash(user.PasswordHash, s.cfg.Params) {
		if hash, herr := HashPassword(password, s.cfg.Params, s.rand); herr == nil {
			_ = s.store.UpdatePasswordHash(ctx, user.ID, hash)
		}
	}

	_ = s.store.RecordAttempt(ctx, email, meta.IP, "login", true)
	_ = s.store.MarkLogin(ctx, user.ID)

	pair, _, err := s.issuePair(ctx, user, meta)
	return pair, err
}

// Refresh rotates a refresh token. Presenting an already-revoked token is
// treated as theft: every session for that user is revoked.
func (s *Service) Refresh(ctx context.Context, plainToken string, meta Meta) (TokenPair, error) {
	if plainToken == "" {
		return TokenPair{}, ErrTokenInvalid
	}
	hash := hashToken(plainToken)

	row, err := s.store.RefreshTokenByHash(ctx, hash)
	if err != nil {
		return TokenPair{}, ErrTokenInvalid
	}

	if row.RevokedAt != nil {
		// Reuse of a rotated token: assume compromise, kill the whole family.
		_ = s.store.RevokeAllForUser(ctx, row.UserID)
		return TokenPair{}, ErrTokenReuse
	}
	if s.now().After(row.ExpiresAt) {
		return TokenPair{}, ErrTokenExpired
	}

	user, err := s.store.UserByID(ctx, row.UserID)
	if err != nil || !user.IsActive {
		return TokenPair{}, ErrInvalidCredentials
	}

	pair, newID, err := s.issuePair(ctx, user, meta)
	if err != nil {
		return TokenPair{}, err
	}
	// Revoke the presented token and link it to its successor. Doing this in
	// one write keeps the chain intact, which is what makes reuse detection
	// (and "revoke the family") possible.
	if err := s.store.RevokeRefreshToken(ctx, row.ID, &newID); err != nil {
		return TokenPair{}, fmt.Errorf("auth: rotate refresh token: %w", err)
	}
	return pair, nil
}

// Logout revokes a single session. Repeat calls are idempotent.
func (s *Service) Logout(ctx context.Context, plainToken string) error {
	if plainToken == "" {
		return nil
	}
	row, err := s.store.RefreshTokenByHash(ctx, hashToken(plainToken))
	if err != nil {
		return nil // unknown token: nothing to revoke, nothing to leak
	}
	return s.store.RevokeRefreshToken(ctx, row.ID, nil)
}

// LogoutAll revokes every session for a user ("sign out everywhere").
func (s *Service) LogoutAll(ctx context.Context, userID string) error {
	return s.store.RevokeAllForUser(ctx, userID)
}

// Authenticate parses an access token and loads the user's current state.
func (s *Service) Authenticate(ctx context.Context, accessToken string) (User, *Claims, error) {
	claims, err := s.cfg.Issuer.Parse(accessToken)
	if err != nil {
		return User{}, nil, ErrUnauthenticated
	}
	user, err := s.store.UserByID(ctx, claims.Subject)
	if err != nil || !user.IsActive {
		return User{}, nil, ErrUnauthenticated
	}
	return user, claims, nil
}

func (s *Service) checkThrottle(ctx context.Context, email, ip string) error {
	since := s.now().Add(-s.cfg.FailureWindow)
	failures, err := s.store.RecentFailures(ctx, email, ip, since)
	if err != nil {
		return nil // never block logins because the audit query failed
	}
	if failures >= s.cfg.MaxFailures {
		return ErrTooManyAttempts
	}
	return nil
}

// issuePair mints both tokens and returns the refresh row id so the caller
// can link a rotation chain without a second lookup.
func (s *Service) issuePair(ctx context.Context, user User, meta Meta) (TokenPair, string, error) {
	access, err := s.cfg.Issuer.Issue(user.ID, user.Role)
	if err != nil {
		return TokenPair{}, "", err
	}
	refresh, err := SessionID(32)
	if err != nil {
		return TokenPair{}, "", err
	}
	expires := s.now().Add(s.cfg.RefreshTTL)
	rowID, err := s.store.StoreRefreshToken(ctx, user.ID, hashToken(refresh), expires, meta.UserAgent, meta.IP)
	if err != nil {
		return TokenPair{}, "", fmt.Errorf("auth: store refresh token: %w", err)
	}
	return TokenPair{
		AccessToken:  access,
		RefreshToken: refresh,
		TokenType:    "Bearer",
		ExpiresIn:    int(s.cfg.Issuer.TTL().Seconds()),
		RefreshExp:   expires,
		User:         user,
	}, rowID, nil
}

// hashToken stores only the hash of a one-time token, so a database dump cannot
// be replayed as a working refresh session or reset link.
func hashToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

func normalizeEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

// dummyHash is a valid argon2id hash of a random value, used to equalise the
// time taken by login for unknown emails.
var dummyHash = "$argon2id$v=19$m=65536,t=3,p=2$c29tZXNhbHR2YWx1ZTEyMw$3Xy0hK2n7wT0k9mZ1sJ8oQ5rV6uY7bN2cD4eF6gH8iI"
