package main

import (
	"context"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/ingestion"
)

// openResolver returns a function that resolves an issuer name exactly as the
// pipeline does, against the real database.
//
// The alternative — hand-labelling which slug each name should become and
// comparing strings — would measure my labelling, not the resolver. Aliases,
// the trigram index and the word-overlap guard are the behaviour under test.
func openResolver() (func(string) (string, error), func()) {
	// The resolver needs a database — aliases, the trigram index and the
	// word-overlap guard are the behaviour under test, and a fake would measure a
	// different program. Fall back to the local development cluster so
	// `make accuracy` works out of the box, and say which database was used, so a
	// reported percentage always has a provenance.
	dsn := os.Getenv("TEST_DATABASE_URL")
	switch {
	case dsn != "":
		fmt.Fprintln(os.Stderr, "accuracy: using TEST_DATABASE_URL")
	case os.Getenv("DATABASE_URL") != "":
		dsn = os.Getenv("DATABASE_URL")
		fmt.Fprintln(os.Stderr, "accuracy: using DATABASE_URL")
	default:
		dsn = "postgres:///tenderradar?host=/tmp/pgsock&port=55432&user=tenderradar_app"
		fmt.Fprintln(os.Stderr, "accuracy: no TEST_DATABASE_URL/DATABASE_URL, using the local cluster")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		os.Exit(2)
	}
	store := ingestion.NewStore(pool)
	return func(name string) (string, error) {
		org, err := store.ResolveOrganization(ctx, name)
		if err != nil {
			return "", err
		}
		return org.Slug, nil
	}, pool.Close
}
