# ADR-0002 — Store documents on the local filesystem (no S3/MinIO)

**Status:** Accepted · **Date:** 2026-12-19 · **Amends:** ADR-0001 §2 (item 3) and §8

---

## 1. Context

ADR-0001 put objects in S3-compatible storage (MinIO locally, R2/S3 in production). For the current stage — local development, then a single-host V1 beta — that adds a service to run, a bucket to provision, credentials to rotate, and a second network hop, in exchange for durability guarantees nobody is asking for yet.

TenderRadar's object profile is also unusual and friendly to a filesystem:

- **Content-addressed.** Every object is named by the SHA-256 of its bytes. Uploading the same page twice is a no-op — which is exactly what makes re-ingesting idempotent.
- **Write-once, read-rarely.** Raw snapshots are written by the worker and read by the parser (or a human during incident review). Nothing gets mutated in place.
- **Small.** A tender PDF is typically 100 KB–5 MB; a portal listing page is a few hundred KB. V1's realistic ceiling is a few GB, not a few TB.
- **No CDN story.** Documents must be served from our own origin anyway — PPRA/agency PDFs in a public bucket would be an unattributed redistribution we explicitly don't want.

## 2. Decision

1. Objects live under **`STORAGE_ROOT`** on disk: `./data/storage` in dev, the named volume `storage` in production.
2. Same **key scheme** as spec §6 — `raw/{source}/{YYYY}/{MM}/{external_id}/{sha256}.{ext}` and `docs/{public_code}/{version}/{sha256}.{ext}`. `source_documents.storage_key` / `tender_documents.storage_key` now hold a **path relative to `STORAGE_ROOT`**.
3. The Go `internal/storage.Local` package replaces the S3 client. Signed URLs are replaced by **HMAC-signed `/files/...` URLs** — the same ergonomics as a presigned GET, zero infrastructure.
4. Backups capture **both** the dump and the document tree (`scripts/backup.sh`).

## 3. How this maps to the previous design

| Before (S3/MinIO) | Now (local FS) |
|---|---|
| `minio` + `minio-init` services | gone — one less container, one less credential |
| `s3.PutObject` | `storage.PutRaw` / `PutDocument` (atomic, fsynced, deduped) |
| Key `raw/epads/2026/12/P25175/<sha>.html` | identical string, now a relative path |
| Presigned GET URL | `SignPath()` → `/files/raw/...?exp=...&sig=...`, HMAC-SHA256 over `path|expiry` |
| Bucket policy | `ServeHTTP` refuses unsigned requests; scraped HTML is forced to `Content-Disposition: attachment` with a `sandbox` CSP so it can never execute on our origin |
| Bucket versioning | not needed — content-addressed filenames are already immutable |

## 4. What the storage package guarantees (and is tested for)

`internal/storage/local.go`, `go test ./internal/storage` — all green:

- **Atomic writes.** Temp file in `tmp/`, `fsync`, `rename`. A crash never leaves a half-written PDF that a parser or a user can serve.
- **Deduplication.** Identical bytes → `Deduplicated: true`, no rewrite. Keyed on SHA-256, verified against file size on hit.
- **Path safety.** `Abs()` rejects absolute paths, `.`/`..` segments, NUL bytes and anything that joins outside the root. Scraped `external_id`s are **attacker-influenced data** (a portal could publish `../../etc/passwd` as a tender id) — this is the boundary that stops it. Rejecting rather than normalising also stops two strings aliasing to one file, which would otherwise make a signed URL reusable for a different object.
- **Size ceiling.** `STORAGE_MAX_BYTES` (50 MiB default) cuts off runaway downloads before they fill the disk.
- **Signed access.** Verified with `hmac.Equal` (constant time), expiry enforced, and the signature covers the path so it can't be swapped.
- **Observability.** `Usage()` gives file count + bytes for a Prometheus gauge. A local disk fills silently — alert at 80%.

## 5. Accepted risks (the honest part)

| Risk | Mitigation now | Fix before scale |
|---|---|---|
| **Disk is the only copy** between backups | Nightly archive to `data/backups` + retention | `rsync`/`rclone` `data/backups` to another machine nightly — this is the gap to close first |
| Disk fills up → writes fail mid-sync | `Usage()` gauge + alert at 80%, size ceiling per file | Move to block storage that can grow, or to R2 once volume justifies it |
| No redundancy if the VPS dies | Document tree can be rebuilt by re-crawling (it's derived data) | Off-host backup restore drill gives a 15-minute RTO |
| Backup and DB on the same disk | Accepted for beta, stated explicitly | Off-host copy (above) |
| Single writer assumption | Worker is a single process; `rename` is atomic, so concurrent writers are safe but uncoordinated | Multi-worker later → keep content addressing, it stays conflict-free |

Nothing here paints us into a corner: the path scheme, the DB columns and the call sites (`PutRaw`, `PutDocument`, `SignPath`) are identical for an S3 driver, so moving to R2 later is one new file implementing the same interface plus a config switch.

## 6. Follow-ups this creates

- `internal/storage/storage.go` — extract the interface (`Put`, `Open`, `Exists`, `Delete`, `SignPath`) so the local and S3 implementations are interchangeable.
- Wire `Usage()` to a Prometheus gauge; alert at 80% of the volume.
- Return `409`/`507` with a clear error when the disk is full instead of a generic 500, and stop the affected source's sync instead of retrying into a full disk.
- Nightly off-host sync of `data/backups` (the single remaining availability gap).
- `.dockerignore` must exclude `data/` — never bake scraped documents into an image layer.
