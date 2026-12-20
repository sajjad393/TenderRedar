package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore is the PostgreSQL implementation of Store. Every query is
// parameterised; nothing is built by string concatenation.
type PgStore struct{ pool *pgxpool.Pool }

// NewPgStore wraps an existing pool so the auth package shares the app pool.
func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

func (s *PgStore) CreateUser(ctx context.Context, email, passwordHash, fullName string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name)
		VALUES ($1, $2, NULLIF($3, ''))
		RETURNING id::text, email, password_hash, COALESCE(full_name, ''), role::text, is_active`,
		email, passwordHash, fullName,
	).Scan(&u.ID, &u.Email, &u.PasswordHash, &u.FullName, &u.Role, &u.IsActive)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return User{}, ErrEmailTaken
		}
		return User{}, fmt.Errorf("auth: create user: %w", err)
	}
	return u, nil
}

func (s *PgStore) UserByEmail(ctx context.Context, email string) (User, error) {
	return s.scanUser(s.pool.QueryRow(ctx, `
		SELECT id::text, email, password_hash, COALESCE(full_name, ''), role::text, is_active
		FROM users WHERE email = $1`, email))
}

func (s *PgStore) UserByID(ctx context.Context, id string) (User, error) {
	return s.scanUser(s.pool.QueryRow(ctx, `
		SELECT id::text, email, password_hash, COALESCE(full_name, ''), role::text, is_active
		FROM users WHERE id = $1::uuid`, id))
}

func (s *PgStore) scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.FullName, &u.Role, &u.IsActive)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrInvalidCredentials
	}
	if err != nil {
		return User{}, fmt.Errorf("auth: load user: %w", err)
	}
	return u, nil
}

func (s *PgStore) UpdatePasswordHash(ctx context.Context, userID, hash string) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1::uuid`, userID, hash)
	return err
}

func (s *PgStore) MarkLogin(ctx context.Context, userID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET last_login_at = NOW() WHERE id = $1::uuid`, userID)
	return err
}

func (s *PgStore) StoreRefreshToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time, userAgent, ip string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO refresh_tokens (user_id, token_hash, expires_at, user_agent, ip_address)
		VALUES ($1::uuid, $2, $3, NULLIF($4, ''), NULLIF($5, '')::inet)
		RETURNING id::text`,
		userID, tokenHash, expiresAt, userAgent, ip,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("auth: store refresh token: %w", err)
	}
	return id, nil
}

func (s *PgStore) RefreshTokenByHash(ctx context.Context, tokenHash string) (RefreshToken, error) {
	var rt RefreshToken
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, user_id::text, token_hash, expires_at, revoked_at
		FROM refresh_tokens WHERE token_hash = $1`, tokenHash,
	).Scan(&rt.ID, &rt.UserID, &rt.TokenHash, &rt.ExpiresAt, &rt.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefreshToken{}, ErrTokenInvalid
	}
	if err != nil {
		return RefreshToken{}, fmt.Errorf("auth: load refresh token: %w", err)
	}
	return rt, nil
}

func (s *PgStore) RevokeRefreshToken(ctx context.Context, id string, replacedBy *string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE refresh_tokens
		SET revoked_at = COALESCE(revoked_at, NOW()), replaced_by = COALESCE($2::uuid, replaced_by)
		WHERE id = $1::uuid`, id, replacedBy)
	return err
}

func (s *PgStore) RevokeAllForUser(ctx context.Context, userID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE refresh_tokens SET revoked_at = NOW()
		WHERE user_id = $1::uuid AND revoked_at IS NULL`, userID)
	return err
}

// CreatePasswordResetToken stores the hash of a reset link. Only the hash is
// kept: the raw token exists in exactly two places, the email and the caller's
// hands.
func (s *PgStore) CreatePasswordResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time, ip string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO password_reset_tokens (user_id, token_hash, expires_at, requested_ip)
		VALUES ($1::uuid, $2, $3, NULLIF($4, '')::inet)`,
		userID, tokenHash, expiresAt, ip)
	return err
}

// ConsumePasswordResetToken atomically marks a token used and returns its owner.
//
// The UPDATE ... WHERE used_at IS NULL is the single-use guarantee: whoever's
// statement reaches the row first wins, and every later attempt — including the
// legitimate user's second click — gets ErrBadResetToken. A read-then-write pair
// would let two concurrent requests both see an unused token and both reset the
// password, which is exactly the race an attacker with a stolen link wants.
func (s *PgStore) ConsumePasswordResetToken(ctx context.Context, tokenHash string, now time.Time) (string, error) {
	var userID string
	err := s.pool.QueryRow(ctx, `
		UPDATE password_reset_tokens
		SET used_at = $2
		WHERE token_hash = $1 AND used_at IS NULL AND expires_at > $2
		RETURNING user_id::text`, tokenHash, now).Scan(&userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrBadResetToken
		}
		return "", err
	}
	return userID, nil
}

// InvalidatePasswordResetTokens retires every unused reset link for a user.
func (s *PgStore) InvalidatePasswordResetTokens(ctx context.Context, userID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE password_reset_tokens SET used_at = NOW()
		WHERE user_id = $1::uuid AND used_at IS NULL`, userID)
	return err
}

func (s *PgStore) RecordAttempt(ctx context.Context, email, ip, action string, succeeded bool) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO auth_attempts (email, ip_address, action, succeeded)
		VALUES (NULLIF($1, ''), NULLIF($2, '')::inet, $3, $4)`,
		email, ip, action, succeeded)
	return err
}

// RecentFailures counts failed logins for an email OR an IP inside the window.
// Counting both means an attacker cannot rotate emails to dodge the limiter.
func (s *PgStore) RecentFailures(ctx context.Context, email, ip string, since time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM auth_attempts
		WHERE action = 'login' AND succeeded = FALSE AND created_at >= $1
		  AND (email = NULLIF($2, '') OR ($3 <> '' AND ip_address = $3::inet))`,
		since, email, ip,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("auth: count failures: %w", err)
	}
	return n, nil
}
