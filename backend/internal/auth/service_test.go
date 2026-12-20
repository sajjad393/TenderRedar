package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func newTestService(t *testing.T) (*Service, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	iss, err := NewTokenIssuer(testSecret, "tenderradar", 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Cheap argon2 params: tests should be fast, and the cost policy is
	// covered by the password tests.
	svc := NewService(store, Config{
		Params:     Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32},
		RefreshTTL: time.Hour,
		Issuer:     iss,
	})
	return svc, store
}

func TestRegisterAndLogin(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	u, err := svc.Register(ctx, "  Ali@Example.COM ", "a-strong-password", "Ali Khan")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if u.Email != "ali@example.com" {
		t.Fatalf("email not normalised: %q", u.Email)
	}

	pair, err := svc.Login(ctx, "ALI@example.com", "a-strong-password", Meta{IP: "1.2.3.4"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if pair.AccessToken == "" || pair.RefreshToken == "" {
		t.Fatal("login did not return a token pair")
	}
	if pair.User.ID != u.ID {
		t.Fatal("logged in as the wrong user")
	}
}

func TestRegisterRejectsDuplicateAndWeakPassword(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "dup@example.com", "a-strong-password", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Register(ctx, "dup@example.com", "another-strong-pw", ""); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("err = %v, want ErrEmailTaken", err)
	}
	if _, err := svc.Register(ctx, "weak@example.com", "short", ""); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("err = %v, want ErrWeakPassword", err)
	}
}

func TestLoginWrongPasswordIsOpaque(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.Register(ctx, "a@example.com", "a-strong-password", "")

	// Unknown email and wrong password must be indistinguishable.
	_, errUnknown := svc.Login(ctx, "nobody@example.com", "a-strong-password", Meta{IP: "9.9.9.9"})
	_, errWrong := svc.Login(ctx, "a@example.com", "wrong-password-here", Meta{IP: "9.9.9.8"})
	if !errors.Is(errUnknown, ErrInvalidCredentials) || !errors.Is(errWrong, ErrInvalidCredentials) {
		t.Fatalf("errors = %v / %v, want both ErrInvalidCredentials", errUnknown, errWrong)
	}
}

func TestLoginThrottle(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.Register(ctx, "a@example.com", "a-strong-password", "")

	for i := 0; i < svc.cfg.MaxFailures; i++ {
		_, _ = svc.Login(ctx, "a@example.com", "wrong-password-here", Meta{IP: "5.5.5.5"})
	}
	_, err := svc.Login(ctx, "a@example.com", "a-strong-password", Meta{IP: "5.5.5.5"})
	if !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("err = %v, want ErrTooManyAttempts on the 6th attempt", err)
	}
}

func TestRefreshRotatesAndReuseRevokesFamily(t *testing.T) {
	svc, store := newTestService(t)
	ctx := context.Background()
	_, _ = svc.Register(ctx, "a@example.com", "a-strong-password", "")
	first, err := svc.Login(ctx, "a@example.com", "a-strong-password", Meta{})
	if err != nil {
		t.Fatal(err)
	}

	second, err := svc.Refresh(ctx, first.RefreshToken, Meta{})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if second.RefreshToken == first.RefreshToken {
		t.Fatal("refresh token was not rotated")
	}

	// Replaying the old token is treated as theft: the whole family dies.
	if _, err := svc.Refresh(ctx, first.RefreshToken, Meta{}); !errors.Is(err, ErrTokenReuse) {
		t.Fatalf("err = %v, want ErrTokenReuse", err)
	}
	if n := store.revokeCount(second.User.ID); n < 2 {
		t.Fatalf("revoked %d sessions, want the whole family (>=2)", n)
	}
	// …and the newest token is now dead too.
	if _, err := svc.Refresh(ctx, second.RefreshToken, Meta{}); !errors.Is(err, ErrTokenReuse) && !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("post-compromise token still usable: %v", err)
	}
}

func TestRefreshRejectsExpiredAndUnknown(t *testing.T) {
	svc, store := newTestService(t)
	ctx := context.Background()
	_, _ = svc.Register(ctx, "a@example.com", "a-strong-password", "")
	pair, _ := svc.Login(ctx, "a@example.com", "a-strong-password", Meta{})

	// Expire it in the store
	for h, rt := range store.sessions {
		rt.ExpiresAt = time.Now().Add(-time.Minute)
		store.sessions[h] = rt
	}
	if _, err := svc.Refresh(ctx, pair.RefreshToken, Meta{}); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("err = %v, want ErrTokenExpired", err)
	}
	if _, err := svc.Refresh(ctx, "not-a-real-token", Meta{}); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("err = %v, want ErrTokenInvalid", err)
	}
}

func TestLogoutIsIdempotent(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.Register(ctx, "a@example.com", "a-strong-password", "")
	pair, _ := svc.Login(ctx, "a@example.com", "a-strong-password", Meta{})

	if err := svc.Logout(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if err := svc.Logout(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("second Logout should be a no-op, got %v", err)
	}
	if err := svc.Logout(ctx, ""); err != nil {
		t.Fatalf("empty token logout: %v", err)
	}
	if _, err := svc.Refresh(ctx, pair.RefreshToken, Meta{}); err == nil {
		t.Fatal("revoked token still refreshed")
	}
}

func TestAuthenticate(t *testing.T) {
	svc, store := newTestService(t)
	ctx := context.Background()
	u, _ := svc.Register(ctx, "a@example.com", "a-strong-password", "")
	pair, _ := svc.Login(ctx, "a@example.com", "a-strong-password", Meta{})

	got, claims, err := svc.Authenticate(ctx, pair.AccessToken)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got.ID != u.ID || claims.Role != "user" {
		t.Fatalf("authenticated as %+v / role %q", got, claims.Role)
	}

	// Deactivating the account invalidates existing access tokens immediately.
	dis := store.byID[u.ID]
	dis.IsActive = false
	store.byID[u.ID] = dis
	store.users[u.Email] = dis
	if _, _, err := svc.Authenticate(ctx, pair.AccessToken); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("deactivated user still authenticated: %v", err)
	}

	if _, _, err := svc.Authenticate(ctx, "garbage"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("garbage token accepted: %v", err)
	}
}
