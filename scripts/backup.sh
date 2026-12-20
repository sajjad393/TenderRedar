#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# Local backup: PostgreSQL dump + the document tree, side by side.
#
#   ./scripts/backup.sh
#   catalogs/ -> {BACKUP_DIR}/tenderradar-<ts>.dump   (+ .sha256)
#   files/    -> {BACKUP_DIR}/storage-<ts>.tar.gz     (+ .sha256, only changed)
#
# Cron (host):  15 2 * * * cd /srv/tenderradar && ./scripts/backup.sh >> /var/log/tr-backup.log 2>&1
#
# !! A backup on the same disk as the database is not a backup. Sync
#    {BACKUP_DIR} to another machine nightly (rsync/rclone to any remote you
#    like). See docs/ADR-0002-local-filesystem-storage.md §5.
# ---------------------------------------------------------------------------
set -euo pipefail

OWNER_URL="${DATABASE_OWNER_URL:?set DATABASE_OWNER_URL}"
BACKUP_DIR="${BACKUP_DIR:-./data/backups}"
STORAGE_ROOT="${STORAGE_ROOT:-}"
DAILY_KEEP="${DAILY_KEEP:-14}"
WEEKLY_KEEP="${WEEKLY_KEEP:-8}"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"

mkdir -p "$BACKUP_DIR"

# ---------------------------------------------------------------------------
# 1. Database
# ---------------------------------------------------------------------------
DB_FILE="$BACKUP_DIR/tenderradar-$STAMP.dump"
echo "[backup] pg_dump -> $DB_FILE"
pg_dump "$OWNER_URL" \
    --format=custom \
    --compress=9 \
    --no-owner \
    --no-privileges \
    --file="$DB_FILE"

# A dump that cannot be listed is a dump that cannot be restored.
pg_restore --list "$DB_FILE" > /dev/null
SIZE=$(stat -c%s "$DB_FILE" 2>/dev/null || stat -f%z "$DB_FILE")
if [[ "$SIZE" -lt 10240 ]]; then
    echo "[backup] FAILED: dump suspiciously small ($SIZE bytes)" >&2
    exit 1
fi
sha256sum "$DB_FILE" > "$DB_FILE.sha256"
echo "[backup] db ok: $((SIZE/1024)) KiB"

# ---------------------------------------------------------------------------
# 2. Documents + raw snapshots (content-addressed, so this is mostly dedupe'd
#    work for tar — but it still needs the disk headroom to read it).
# ---------------------------------------------------------------------------
if [[ -n "$STORAGE_ROOT" && -d "$STORAGE_ROOT" ]]; then
    FILES_TAR="$BACKUP_DIR/storage-$STAMP.tar.gz"
    echo "[backup] archiving $STORAGE_ROOT -> $FILES_TAR"
    tar -C "$(dirname "$STORAGE_ROOT")" \
        --exclude='*/tmp/*' \
        -czf "$FILES_TAR" "$(basename "$STORAGE_ROOT")"
    sha256sum "$FILES_TAR" > "$FILES_TAR.sha256"
    echo "[backup] files ok: $(du -h "$FILES_TAR" | cut -f1)"
else
    echo "[backup] STORAGE_ROOT unset or missing — skipping document archive" >&2
fi

# ---------------------------------------------------------------------------
# 3. Retention — Sunday dumps are also kept as weekly
# ---------------------------------------------------------------------------
if [[ "$(date -u +%u)" == "7" ]]; then
    mkdir -p "$BACKUP_DIR/weekly"
    cp "$DB_FILE"   "$BACKUP_DIR/weekly/tenderradar-weekly-$STAMP.dump"
    [[ -f "${FILES_TAR:-}" ]] && cp "${FILES_TAR:-}" "$BACKUP_DIR/weekly/storage-weekly-$STAMP.tar.gz"
fi

find "$BACKUP_DIR" -maxdepth 1 -name 'tenderradar-*.dump*' -mtime "+$DAILY_KEEP" -delete
find "$BACKUP_DIR" -maxdepth 1 -name 'storage-*.tar.gz*'   -mtime "+$DAILY_KEEP" -delete
if [[ -d "$BACKUP_DIR/weekly" ]]; then
    find "$BACKUP_DIR/weekly" \( -name '*.dump*' -o -name '*.tar.gz*' \) -mtime "+$((WEEKLY_KEEP * 7))" -delete
fi

echo "[backup] done -> $BACKUP_DIR"
