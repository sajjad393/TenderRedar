#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# Tiny forward-only migration runner — no external tool required.
#   * applies backend/migrations/*.sql in lexical order
#   * records name + sha256 in schema_migrations
#   * refuses to continue if an already-applied file changed (drift guard)
#
# Usage:
#   DATABASE_OWNER_URL=postgres://... ./scripts/migrate.sh
#   ./scripts/migrate.sh --status
#   ./scripts/migrate.sh --baseline   # record what is already in the database
#                                     # without running it (see below)
# ---------------------------------------------------------------------------
set -euo pipefail

MIGRATIONS_DIR="${MIGRATIONS_DIR:-$(cd "$(dirname "$0")/.." && pwd)/backend/migrations}"
OWNER_URL="${DATABASE_OWNER_URL:-postgres://tenderradar:dev_owner_pw@localhost:5432/tenderradar?sslmode=disable}"

psql_owner() { psql "$OWNER_URL" -v ON_ERROR_STOP=1 -q "$@"; }

psql_owner <<'SQL'
CREATE TABLE IF NOT EXISTS schema_migrations (
    name        TEXT PRIMARY KEY,
    checksum    TEXT NOT NULL,
    applied_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
SQL

# A database built before this runner existed (or by an older deployment) has
# the tables but no row in schema_migrations. --baseline records every file that
# is already applied, using the *current* file contents as the checksum, so
# later runs can detect drift. It refuses to baseline a database that is missing
# any of the migrations, because "record it as applied" must never mean "skip
# something that never ran".
if [[ "${1:-}" == "--baseline" ]]; then
    shopt -s nullglob
    files=("$MIGRATIONS_DIR"/*.sql)
    # Each migration's own sentinel: the object it creates. A file with no entry
    # here cannot be baselined, so a new migration can never be recorded as
    # applied by accident — which is exactly the bug the first version of this
    # flag had.
    declare -A sentinel=(
        ["0001_init.sql"]="public.tenders"
        ["0002_auth.sql"]="public.refresh_tokens"
        ["0003_gaps.sql"]="public.date_precision"
        ["0004_documents.sql"]="public.document_attempts"
        ["0005_document_attempts.sql"]="public.document_attempts"
        ["0006_admin.sql"]="public.admin_reviews"
        ["0007_search.sql"]="public.tender_categories"
        ["0008_scheduler.sql"]="public.source_sync_logs"
        ["0009_alerts.sql"]="public.notification_deliveries"
        ["0010_universal.sql"]="public.web_sites"
        ["0011_job_retry.sql"]="public.web_jobs"
    )
    for f in "${files[@]}"; do
        name="$(basename "$f")"
        recorded="$(psql "$OWNER_URL" -tA -c "SELECT checksum FROM schema_migrations WHERE name = '$name';")"
        [[ -n "$recorded" ]] && continue

        object="${sentinel[$name]:-}"
        if [[ -z "$object" ]]; then
            echo "refusing to baseline $name: no sentinel known for it, so there is no proof it ran" >&2
            exit 1
        fi
        exists="$(psql "$OWNER_URL" -tA -c "SELECT to_regclass('$object') IS NOT NULL;")"
        if [[ "$exists" != "t" ]]; then
            echo "refusing to baseline $name: $object is missing, so it never ran" >&2
            exit 1
        fi
        checksum="$(sha256sum "$f" | awk '{print $1}')"
        psql_owner -c "INSERT INTO schema_migrations (name, checksum) VALUES ('$name', '$checksum');" >/dev/null
        echo "baseline $name"
    done
    echo "baseline complete"
    exit 0
fi

if [[ "${1:-}" == "--status" ]]; then
    psql "$OWNER_URL" -c "SELECT name, applied_at FROM schema_migrations ORDER BY name;"
    exit 0
fi

shopt -s nullglob
files=("$MIGRATIONS_DIR"/*.sql)
if [[ ${#files[@]} -eq 0 ]]; then
    echo "no migration files in $MIGRATIONS_DIR" >&2
    exit 1
fi

for f in "${files[@]}"; do
    name="$(basename "$f")"
    checksum="$(sha256sum "$f" | awk '{print $1}')"
    recorded="$(psql "$OWNER_URL" -tA -c "SELECT checksum FROM schema_migrations WHERE name = '$name';")"

    if [[ -n "$recorded" ]]; then
        if [[ "$recorded" != "$checksum" ]]; then
            echo "DRIFT: $name was already applied but the file changed." >&2
            echo "       applied=$recorded current=$checksum" >&2
            echo "       Create a new migration instead of editing history." >&2
            exit 1
        fi
        echo "skip   $name (already applied)"
        continue
    fi

    echo "apply  $name"
    psql "$OWNER_URL" -v ON_ERROR_STOP=1 -1 -f "$f" >/dev/null
    psql_owner -c "INSERT INTO schema_migrations (name, checksum) VALUES ('$name', '$checksum');"
done

echo "done. tables:"
psql "$OWNER_URL" -c "\dt" | tail -n +3 | head -40
