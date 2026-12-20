#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# Restore a database dump, and (if present) the matching document archive.
#
#   TARGET_URL=postgres://tenderradar:pw@host:5432/tenderradar_restore \
#     ./scripts/restore.sh ./data/backups/tenderradar-20261219T021500Z.dump
#
# The document archive is looked up by timestamp in the same directory; pass
# --no-files to restore the database only.
#
# Drill it monthly:  make restore-drill
# A backup you have never restored is not a backup.
# ---------------------------------------------------------------------------
set -euo pipefail

FILE="${1:?usage: restore.sh <dumpfile> [--force] [--no-files]}"
shift || true
FORCE=""; RESTORE_FILES=1
for arg in "$@"; do
    case "$arg" in
        --force)    FORCE="--force" ;;
        --no-files) RESTORE_FILES=0 ;;
        *) echo "unknown arg: $arg" >&2; exit 1 ;;
    esac
done

TARGET_URL="${TARGET_URL:?set TARGET_URL}"
[[ -f "$FILE" ]] || { echo "no such file: $FILE" >&2; exit 1; }

EXISTING="$(psql "$TARGET_URL" -tA -c \
  "SELECT count(*) FROM information_schema.tables WHERE table_schema='public';")"
if [[ "$EXISTING" -gt 0 && "$FORCE" != "--force" ]]; then
    echo "refusing: target already has $EXISTING tables in public (pass --force)" >&2
    exit 1
fi

# ---------------------------------------------------------------------------
# 1. Database
# ---------------------------------------------------------------------------
if [[ -f "$FILE.sha256" ]]; then
    echo "[restore] verifying dump checksum"
    sha256sum -c "$FILE.sha256"
fi

echo "[restore] restoring $FILE"
pg_restore --dbname="$TARGET_URL" \
    --no-owner --no-privileges \
    --exit-on-error \
    --single-transaction \
    "$FILE"

psql "$TARGET_URL" -c "
    SELECT 'organizations' AS t, count(*) FROM organizations
    UNION ALL SELECT 'tender_sources', count(*) FROM tender_sources
    UNION ALL SELECT 'tenders',        count(*) FROM tenders
    UNION ALL SELECT 'documents',      count(*) FROM tender_documents
    UNION ALL SELECT 'users',          count(*) FROM users;"

# ---------------------------------------------------------------------------
# 2. Documents + raw snapshots
# ---------------------------------------------------------------------------
if [[ "$RESTORE_FILES" -eq 1 ]]; then
    STAMP="$(basename "$FILE" | sed -E 's/^tenderradar-//; s/\.dump$//')"
    FILES_TAR="$(dirname "$FILE")/storage-$STAMP.tar.gz"

    if [[ -f "$FILES_TAR" ]]; then
        STORAGE_ROOT="${STORAGE_ROOT:?set STORAGE_ROOT to restore documents}"
        if [[ -f "$FILES_TAR.sha256" ]]; then
            echo "[restore] verifying document archive checksum"
            sha256sum -c "$FILES_TAR.sha256"
        fi
        if [[ -d "$STORAGE_ROOT" && -n "$(ls -A "$STORAGE_ROOT" 2>/dev/null)" ]]; then
            echo "refusing: $STORAGE_ROOT is not empty (move it aside first)" >&2
            exit 1
        fi
        mkdir -p "$STORAGE_ROOT"
        echo "[restore] extracting documents -> $STORAGE_ROOT"
        tar -C "$(dirname "$STORAGE_ROOT")" -xzf "$FILES_TAR"
        echo "[restore] files: $(find "$STORAGE_ROOT" -type f | wc -l) objects"
    else
        echo "[restore] no document archive for this timestamp; DB only"
        echo "          (tender_documents.storage_key will point at missing files)"
    fi
fi

echo "[restore] done"
