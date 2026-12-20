#!/usr/bin/env bash
# Run the Go test suite against a throwaway database built from migrations.
#
# Why this exists (spec §10 "Test isolation"): the integration tests write real
# rows, so pointing them at the development database means a half-finished test
# can pollute the data an operator is looking at, and a schema that drifted from
# the migration files goes unnoticed because nobody re-applies them. This script
# creates a second database, applies every migration and the seed from scratch,
# runs the suite against it, and drops it — so every run starts from the same
# known state and the migration files are exercised every time.
#
#   ./scripts/test_db.sh                 # whole suite
#   ./scripts/test_db.sh ./internal/...  # any go test arguments
#
# Environment:
#   TEST_DATABASE_ADMIN_URL  privilege to create databases
#                            (default: postgres://tenderradar@/postgres?host=/tmp/pgsock&port=55432)
#   TEST_DATABASE_APP_URL    connection string for the application role, with
#                            {db} standing in for the throwaway database name.
#                            Set this when Postgres is reachable over TCP (CI, a
#                            service container) instead of the local socket.
#                            e.g. postgres://tenderradar_app:pw@127.0.0.1:5432/{db}
#   KEEP_TEST_DB=1           leave the database behind for inspection
set -euo pipefail

cd "$(dirname "$0")/.."
BACKEND_DIR="$PWD"
export LD_LIBRARY_PATH="${LD_LIBRARY_PATH:-/usr/lib/x86_64-linux-gnu}"

ADMIN_URL="${TEST_DATABASE_ADMIN_URL:-postgres://tenderradar@/postgres?host=/tmp/pgsock&port=55432}"
DB_NAME="${TEST_DB_NAME:-tr_test_$(date +%s)_$$}"

# The app connects as tenderradar_app; the admin URL is only used to create the
# database, apply migrations and drop it at the end.
APP_URL_BASE="${TEST_DATABASE_HOST:-postgres:///}"

say() { printf '\033[36m==>\033[0m %s\n' "$*"; }

cleanup() {
  if [[ "${KEEP_TEST_DB:-0}" == "1" ]]; then
    say "kept database $DB_NAME (drop it with: psql "$ADMIN_URL" -c 'DROP DATABASE $DB_NAME')"
    return
  fi
  psql "$ADMIN_URL" -q -c "DROP DATABASE IF EXISTS $DB_NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

say "creating $DB_NAME"
psql "$ADMIN_URL" -q -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $DB_NAME"
psql "$ADMIN_URL" -q -v ON_ERROR_STOP=1 -c "CREATE DATABASE $DB_NAME"

# Migrations are applied one file at a time in filename order: they are written
# to run as separate transactions, and psql -f per file is what the deploy path
# does too.
# psql -d replaces the whole connection string, so the target database is
# swapped inside the URL instead: the socket directory and port must survive.
# Replace only the database name, keeping scheme, credentials, host, port and
# socket parameters: scheme://[user[:pw]@]host[:port]/<db>[?opts]
DB_URL="$(printf '%s' "$ADMIN_URL" | sed -E "s#(://([^@/]*@)?[^/]*/)[^?]*#\1$DB_NAME#")"

say "applying migrations"
for f in migrations/*.sql; do
  psql "$DB_URL" -q -v ON_ERROR_STOP=1 -f "$f" >/dev/null
done
for f in migrations/seed/*.sql; do
  psql "$DB_URL" -q -v ON_ERROR_STOP=1 -f "$f" >/dev/null
done

# The application role needs to see everything the migrations just created.
psql "$DB_URL" -q -v ON_ERROR_STOP=1 <<'SQL'
GRANT USAGE ON SCHEMA public TO tenderradar_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tenderradar_app;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO tenderradar_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenderradar_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT USAGE, SELECT ON SEQUENCES TO tenderradar_app;
SQL

if [[ -n "${TEST_DATABASE_APP_URL:-}" ]]; then
  export TEST_DATABASE_URL="${TEST_DATABASE_APP_URL//\{db\}/$DB_NAME}"
else
  export TEST_DATABASE_URL="${APP_URL_BASE}${DB_NAME}?host=/tmp/pgsock&port=55432&user=tenderradar_app"
fi
export REDIS_URL="${REDIS_URL:-redis://127.0.0.1:6379/0}"
say "TEST_DATABASE_URL=$TEST_DATABASE_URL"
say "running go test ${*:-./...}"
go test "${@:-./...}" -count=1
