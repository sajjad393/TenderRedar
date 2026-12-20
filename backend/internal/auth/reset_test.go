package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Password reset: the flow the product needs but the spec's test matrix lists
// only as "reset single-use". These tests cover the properties that make it
// safe: no account enumeration, atomic single use, expiry, and old sessions
// dying when the password changes.

func TestRequestPasswordResetDoesNotRevealAccounts(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "known@example.pk", "RegisteredPass12345!", "Known"); err != nil {
		t.Fatal(err)
	}

	tok, err := svc.RequestPasswordReset(ctx, "known@example.pk", "127.0.0.1")
	if err != nil {
		t.Fatalf("known address: %v", err)
	}
	if tok == "" {
		t.Fatal("no token issued for a real account")
	}

	unknown, err := svc.RequestPasswordReset(ctx, "nobody@example.pk", "127.0.0.1")
	if err != nil {
		t.Fatalf("unknown address returned an error (%v) — that is an enumeration oracle", err)
	}
	if unknown != "" {
		t.Fatal("a token was issued for an address with no account")
	}
}

func TestResetTokenIsSingleUse(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "single@example.pk", "FirstPassword123!", "Single"); err != nil {
		t.Fatal(err)
	}
	tok, err := svc.RequestPasswordReset(ctx, "single@example.pk", "127.0.0.1")
	if err != nil || tok == "" {
		t.Fatalf("request: %v (token %q)", err, tok)
	}

	if _, err := svc.ResetPassword(ctx, tok, "SecondPassword456!"); err != nil {
		t.Fatalf("first use: %v", err)
	}

	// Second use, even with a perfectly good password, must fail.
	_, err = svc.ResetPassword(ctx, tok, "ThirdPassword789!")
	if !errors.Is(err, ErrBadResetToken) {
		t.Fatalf("second use of a reset token = %v, want ErrBadResetToken", err)
	}

	// And the password from the first use is the one that works.
	if _, err := svc.Login(ctx, "single@example.pk", "SecondPassword456!", Meta{}); err != nil {
		t.Fatalf("login with the new password: %v", err)
	}
	if _, err := svc.Login(ctx, "single@example.pk", "ThirdPassword789!", Meta{}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("the rejected second reset changed the password anyway (%v)", err)
	}
}

func TestResetTokenExpires(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "expiry@example.pk", "FirstPassword123!", "Expiry"); err != nil {
		t.Fatal(err)
	}
	tok, err := svc.RequestPasswordReset(ctx, "expiry@example.pk", "127.0.0.1")
	if err != nil || tok == "" {
		t.Fatalf("request: %v", err)
	}

	// Move the clock past the token's life rather than sleeping.
	svc.now = func() time.Time { return time.Now().Add(ResetTokenTTL + time.Minute) }
	if _, err := svc.ResetPassword(ctx, tok, "SecondPassword456!"); !errors.Is(err, ErrBadResetToken) {
		t.Fatalf("expired token accepted: %v", err)
	}
}

func TestNewResetRequestRetiresTheOldLink(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "twice@example.pk", "FirstPassword123!", "Twice"); err != nil {
		t.Fatal(err)
	}
	first, err := svc.RequestPasswordReset(ctx, "twice@example.pk", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.RequestPasswordReset(ctx, "twice@example.pk", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("two requests returned the same token")
	}
	if _, err := svc.ResetPassword(ctx, first, "SecondPassword456!"); !errors.Is(err, ErrBadResetToken) {
		t.Fatalf("the superseded link still works (%v) — an old email must not stay a key", err)
	}
	if _, err := svc.ResetPassword(ctx, second, "SecondPassword456!"); err != nil {
		t.Fatalf("the newest link should work: %v", err)
	}
}

// TestResetRevokesExistingSessions is the reason a reset exists at all: if the
// account is being recovered because somebody else got in, leaving their session
// alive defeats the point.
func TestResetRevokesExistingSessions(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "sessions@example.pk", "FirstPassword123!", "Sessions"); err != nil {
		t.Fatal(err)
	}
	pair, err := svc.Login(ctx, "sessions@example.pk", "FirstPassword123!", Meta{})
	if err != nil {
		t.Fatal(err)
	}

	tok, err := svc.RequestPasswordReset(ctx, "sessions@example.pk", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ResetPassword(ctx, tok, "SecondPassword456!"); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Refresh(ctx, pair.RefreshToken, Meta{}); !errors.Is(err, ErrTokenReuse) && !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("a session issued before the reset still refreshes (%v)", err)
	}
}

func TestResetRejectsWeakAndMissingTokens(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "weak@example.pk", "FirstPassword123!", "Weak"); err != nil {
		t.Fatal(err)
	}
	tok, err := svc.RequestPasswordReset(ctx, "weak@example.pk", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ResetPassword(ctx, tok, "short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("weak password accepted: %v", err)
	}
	// The link must survive a rejected attempt: the user mistyped, they did not
	// burn their one chance.
	if _, err := svc.ResetPassword(ctx, tok, "SecondPassword456!"); err != nil {
		t.Fatalf("token was consumed by a failed attempt: %v", err)
	}
	if _, err := svc.ResetPassword(ctx, "", "SecondPassword456!"); !errors.Is(err, ErrBadResetToken) {
		t.Fatalf("empty token = %v, want ErrBadResetToken", err)
	}
}

// TestResetHTTPEndpoints exercises the two routes the web form calls, including
// the CSRF exemption question: they are pre-session POSTs, so they must be
// reachable without a CSRF cookie but still return the neutral 202.
func TestResetHTTPEndpoints(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "http@example.pk", "FirstPassword123!", "Http"); err != nil {
		t.Fatal(err)
	}

	mailed := make(chan string, 1)
	h := &Handlers{Svc: svc, BaseURL: "https://tenderradar.pk", Mail: resetMailerFunc(
		func(_ context.Context, to, _, link string) error {
			if to != "http@example.pk" {
				t.Errorf("mail sent to %q", to)
			}
			mailed <- link
			return nil
		})}
	r := testRouter(h)

	// Known address: 202 always.
	rec := postJSON(t, r, "/api/v1/auth/forgot-password", `{"email":"http@example.pk"}`, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("forgot-password = %d, want 202", rec.Code)
	}
	// Unknown address: identical response.
	rec = postJSON(t, r, "/api/v1/auth/forgot-password", `{"email":"ghost@example.pk"}`, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("unknown address = %d, want the same 202", rec.Code)
	}

	var link string
	select {
	case link = <-mailed:
	case <-time.After(2 * time.Second):
		t.Fatal("no reset mail was sent")
	}
	if !strings.HasPrefix(link, "https://tenderradar.pk/reset-password?token=") {
		t.Fatalf("link = %q", link)
	}
	raw := strings.TrimPrefix(link, "https://tenderradar.pk/reset-password?token=")

	// Reset with the token from the mail.
	body, _ := json.Marshal(map[string]string{"token": raw, "password": "SecondPassword456!"})
	rec = postJSON(t, r, "/api/v1/auth/reset-password", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset = %d (%s)", rec.Code, rec.Body.String())
	}
	// Replaying it fails with a 400 the web page can show.
	rec = postJSON(t, r, "/api/v1/auth/reset-password", string(body), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed reset = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "invalid_reset_token") {
		t.Fatalf("replay body = %s", rec.Body.String())
	}
}

type resetMailerFunc func(ctx context.Context, to, fullName, link string) error

func (f resetMailerFunc) SendPasswordReset(ctx context.Context, to, fullName, link string) error {
	return f(ctx, to, fullName, link)
}
