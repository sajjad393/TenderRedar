package auth

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Integration test — runs only when TEST_DATABASE_URL points at a migrated
// database (the app role is enough):
//
//	TEST_DATABASE_URL=postgres://tenderradar_app:…@localhost:5432/tenderradar \
//	  go test ./internal/auth -run TestPgStore -v
func newPgStore(t *testing.T) (*PgStore, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping live Postgres test")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return NewPgStore(pool), pool
}

func TestPgStoreLifecycle(t *testing.T) {
	store, pool := newPgStore(t)
	ctx := context.Background()

	email := "pgtest+" + time.Now().Format("150405.000000000") + "@example.com"
	hash, err := HashPassword("a-strong-password", Argon2Params{
		Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	}, cryptoRandFill)
	if err != nil {
		t.Fatal(err)
	}

	user, err := store.CreateUser(ctx, email, hash, "PG Test")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE email = $1`, email)
	})

	// Unique email is enforced by the database, surfaced as a domain error.
	if _, err := store.CreateUser(ctx, email, hash, ""); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("duplicate email err = %v, want ErrEmailTaken", err)
	}

	// Round-trip the hash exactly as stored.
	loaded, err := store.UserByEmail(ctx, email)
	if err != nil {
		t.Fatalf("UserByEmail: %v", err)
	}
	if ok, err := VerifyPassword("a-strong-password", loaded.PasswordHash); err != nil || !ok {
		t.Fatalf("stored hash does not verify: %v %v", ok, err)
	}
	if loaded.Role != "user" || !loaded.IsActive {
		t.Fatalf("defaults wrong: %+v", loaded)
	}

	// Refresh token storage + lookup
	plain, _ := SessionID(32)
	h := hashToken(plain)
	id, err := store.StoreRefreshToken(ctx, user.ID, h, time.Now().Add(time.Hour), "go-test", "203.0.113.7")
	if err != nil {
		t.Fatalf("StoreRefreshToken: %v", err)
	}
	row, err := store.RefreshTokenByHash(ctx, h)
	if err != nil {
		t.Fatalf("RefreshTokenByHash: %v", err)
	}
	if row.ID != id || row.UserID != user.ID || row.RevokedAt != nil {
		t.Fatalf("stored row wrong: %+v", row)
	}

	// Revoke + rotation link
	second, _ := SessionID(32)
	h2 := hashToken(second)
	id2, _ := store.StoreRefreshToken(ctx, user.ID, h2, time.Now().Add(time.Hour), "", "")
	if err := store.RevokeRefreshToken(ctx, id, &id2); err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}
	revoked, _ := store.RefreshTokenByHash(ctx, h)
	if revoked.RevokedAt == nil {
		t.Fatal("token was not revoked")
	}

	// Attempts drive the throttle query
	for i := 0; i < 3; i++ {
		_ = store.RecordAttempt(ctx, email, "203.0.113.7", "login", false)
	}
	n, err := store.RecentFailures(ctx, email, "203.0.113.7", time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("RecentFailures: %v", err)
	}
	if n < 3 {
		t.Fatalf("RecentFailures = %d, want >= 3", n)
	}

	// Revoke-all kills every live session for the user
	if err := store.RevokeAllForUser(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if row, _ := store.RefreshTokenByHash(ctx, h2); row.RevokedAt == nil {
		t.Fatal("RevokeAllForUser left a live session")
	}
}

// TestPgServiceEndToEnd exercises the whole auth flow against real Postgres.
func TestPgServiceEndToEnd(t *testing.T) {
	store, pool := newPgStore(t)
	ctx := context.Background()

	iss, err := NewTokenIssuer("0123456789abcdef0123456789abcdef", "tenderradar", 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(store, Config{
		Params: Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32},
		Issuer: iss,
	})

	email := "e2e+" + time.Now().Format("150405.000000000") + "@example.com"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE email = $1`, email)
	})

	if _, err := svc.Register(ctx, email, "a-strong-password", "E2E"); err != nil {
		t.Fatalf("Register: %v", err)
	}
	first, err := svc.Login(ctx, email, "a-strong-password", Meta{IP: "203.0.113.20"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, _, err := svc.Authenticate(ctx, first.AccessToken); err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	second, err := svc.Refresh(ctx, first.RefreshToken, Meta{IP: "203.0.113.20"})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if second.RefreshToken == first.RefreshToken {
		t.Fatal("refresh token not rotated")
	}

	// Replay detection against the real unique index + revoked_at column
	if _, err := svc.Refresh(ctx, first.RefreshToken, Meta{}); !errors.Is(err, ErrTokenReuse) {
		t.Fatalf("expected ErrTokenReuse, got %v", err)
	}

	// The compromise response revoked the family, so the newest token is dead.
	var live int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM refresh_tokens rt JOIN users u ON u.id = rt.user_id
		 WHERE u.email = $1 AND rt.revoked_at IS NULL`, email).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("%d refresh tokens still live after reuse detection", live)
	}
}
