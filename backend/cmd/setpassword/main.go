// Command setpassword sets a user's password. It exists because there is no
// email delivery in this deployment yet (Phase 9), so the password-reset flow
// cannot be used to recover an operator account.
//
// Usage:
//
//	DATABASE_URL=… go run ./cmd/setpassword -email demo@tenderradar.pk -role admin
//
// The password is read from TD_PASSWORD so it never lands in shell history or
// in the process argument list.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/config"
)

func main() {
	email := flag.String("email", "", "user email to update")
	role := flag.String("role", "", "optionally set the role too (user|reviewer|admin)")
	flag.Parse()

	pw := os.Getenv("TD_PASSWORD")
	if *email == "" || len(pw) < 12 {
		fmt.Fprintln(os.Stderr, "usage: TD_PASSWORD=<12+ chars> setpassword -email <email> [-role admin]")
		os.Exit(2)
	}
	// Only the database location matters here: this tool has to run when the
	// rest of the configuration is missing or being rotated.
	dsn, err := config.DatabaseURL()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	// SetPassword only hashes and revokes; no token is ever minted, so a
	// throwaway key is fine when JWT_SECRET is absent.
	secret := os.Getenv("JWT_SECRET")
	if len(secret) < 32 {
		secret = strings.Repeat("0", 32)
	}
	issuer, err := auth.NewTokenIssuer(secret, "tenderradar", 15*time.Minute)
	if err != nil {
		fmt.Fprintf(os.Stderr, "token issuer: %v\n", err)
		os.Exit(1)
	}
	store := auth.NewPgStore(pool)
	svc := auth.NewService(store, auth.Config{Issuer: issuer, RefreshTTL: 30 * 24 * time.Hour})

	addr := strings.ToLower(strings.TrimSpace(*email))
	user, err := store.UserByEmail(ctx, addr)
	created := false
	if err != nil {
		// A fresh install has no operator at all, so this is also the only way
		// in: create the account instead of failing. Register applies the
		// password policy and stores the argon2id hash.
		if *role == "" {
			fmt.Fprintf(os.Stderr,
				"no user with email %s (pass -role to create it): %v\n", addr, err)
			os.Exit(1)
		}
		user, err = svc.Register(ctx, addr, pw, "Operator")
		if err != nil {
			fmt.Fprintf(os.Stderr, "create user: %v\n", err)
			os.Exit(1)
		}
		created = true
	}
	// SetPassword enforces the policy and revokes existing sessions.
	if !created {
		if err := svc.SetPassword(ctx, user.ID, pw); err != nil {
			fmt.Fprintf(os.Stderr, "set password: %v\n", err)
			os.Exit(1)
		}
	}
	if *role != "" {
		if _, err := pool.Exec(ctx, `UPDATE users SET role = $2, updated_at = now() WHERE id = $1`,
			user.ID, *role); err != nil {
			fmt.Fprintf(os.Stderr, "set role: %v\n", err)
			os.Exit(1)
		}
	}
	slog.Info("operator ready", "email", user.Email, "role", *role,
		"created", created, "sessions_revoked", !created)
}
