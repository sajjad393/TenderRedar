// Package database owns the PostgreSQL connection pool and the small set of
// error-mapping helpers the API needs. It connects with the app role, which
// has DML but no DDL privileges (see infra/postgres/01_roles.sh).
package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DB wraps a pgx pool with the handful of operations the services need.
type DB struct {
	pool *pgxpool.Pool
}

// New parses the URL, applies a sane pool size and verifies connectivity.
func New(ctx context.Context, url string, maxConns int32) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("database: parse config: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("database: connect: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: ping: %w", err)
	}
	return &DB{pool: pool}, nil
}

// Pool exposes the underlying pool for repositories.
func (d *DB) Pool() *pgxpool.Pool { return d.pool }

// Ping is what /ready checks.
func (d *DB) Ping(ctx context.Context) error {
	if d == nil || d.pool == nil {
		return errors.New("database: not connected")
	}
	return d.pool.Ping(ctx)
}

// Close releases every connection.
func (d *DB) Close() {
	if d != nil && d.pool != nil {
		d.pool.Close()
	}
}

// ServerInfo reports version and database name for the admin dashboard.
func (d *DB) ServerInfo(ctx context.Context) (version, dbname string, err error) {
	row := d.pool.QueryRow(ctx, `SELECT version(), current_database()`)
	err = row.Scan(&version, &dbname)
	return version, dbname, err
}

// IsNotFound reports whether an error is "no rows".
func IsNotFound(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// IsUniqueViolation reports whether an error is a 23505 unique violation,
// which the API maps to 409 rather than 500.
func IsUniqueViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return false
}

// IsFKViolation reports whether an error is a 23503 foreign-key violation.
func IsFKViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23503"
	}
	return false
}
