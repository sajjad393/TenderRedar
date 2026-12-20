# TenderRadar — Universal Extraction Platform · Final Delivery Report

**Date:** 2026-12-20 · **Repo:** `/home/user/tenderradar` · **Audit this report follows:** `docs/UPGRADE-AUDIT.md`

This report separates what was **already implemented**, what was **reused**, what was
**improved**, what was **newly implemented**, and what is **still pending**. Every claim in
sections 2–4 is backed by a command that was run in this workspace; the commands and their
output are in §6. Nothing in this document is aspirational.

---

## 1. The two jobs the request asked for

| Goal | Status | Where |
|---|---|---|
| Keep TenderRadar as the Pakistan (Islamabad/Rawalpindi HQ) tender intelligence system | **Unchanged and still working** | `/tenders`, `/tenders/{code}`, `/organizations`, `/sources`, worker connectors, digests |
| Add a universal data-extraction platform for non-tender sites | **Delivered** | `/my-data`, `/my-data/new`, `/my-data/{id}`, `/admin/extraction`, `/api/v1/me/*`, `/api/v1/admin/extraction/*` |

Nothing that already worked was replaced. The tender directory, its auth, its scheduler, its
scrapers, its PDF/document stack and its design tokens are the same code paths as before —
the extraction platform extends them.

---

## 2. Already implemented (before this phase, untouched)

These existed and were **not** rewritten. They are listed because the request's acceptance
criteria depend on them, and because claiming them as "new" would be dishonest.

| Capability | Evidence in repo |
|---|---|
| Tender model, normalisation, dedup (tiers + versions), exclusions, scope rules | `internal/ingestion/*` |
| Source fetch layer: SSRF guard, robots.txt, rate limiting, circuit breaker, snapshots | `internal/sources/*` |
| Connectors + registry (CDA, NUST, manual import) | `internal/connectors/*` |
| Ingestion pipeline with org resolution and quarantine | `internal/pipeline/pipeline.go` |
| Scheduler: Redis leases, jitter, reclaim, deadline sweep, retention | `internal/scheduler/*`, `cmd/worker` |
| Auth: argon2id, JWT, rotating refresh, roles, CSRF, reset | `internal/auth/*` |
| Public API + admin API + operator console | `internal/api/*`, `web/app/admin/*` |
| Documents: fetch, scan, content-addressed storage, OCR sidecar, signed downloads | `internal/documents/*`, `storage/*`, `ocr-worker/` |
| Email digests, unsubscribe, suppressions | `internal/notify/*` |
| Test matrix: contract test, Playwright smoke, load test, accuracy set | `internal/*_test.go`, `web/e2e/*`, `cmd/{loadtest,accuracy}` |

---

## 3. Reused (the request says "no duplicates" — this is how it was honoured)

| Reused component | How the extraction platform uses it | Why not a second copy |
|---|---|---|
| **Scheduler / worker loop** | One added step inside `cmd/worker`'s existing `runOnce`: `QueueScheduled` + `RunQueued`, plus a `-extract-only` flag for operators | A second scheduler would mean two clocks, two lockers and two definitions of "due" |
| **Redis locker** | Extraction targets are claimed through the same `scheduler.Locker` (`ClaimJob` per job row) | Two workers cannot double-run a target |
| **`sources.Client` fetch stack** | `extract.HTTPFetcher` builds per-site clients on top of `sources.NewClient` | robots.txt, rate limits, byte caps, retries and the SSRF guard come for free and are already tested |
| **Storage** | Export files go through `storage.Store.Put`/`Open` alongside documents | One retention policy, one backup, one signed-URL surface |
| **Auth, roles, CSRF, rate limits** | `/me/*` uses `requireUser` + `auth.RequireCSRF`; admin routes use `auth.RequireRole("reviewer"/"admin")` | No second auth system |
| **`ingestion.Store` + `Normalize` + `UpsertTender`** | Tender promotion calls exactly the connector path | Date rules, notice classification and dedup cannot drift |
| **`admin_reviews` queue** | `classification_review` and `unknown_organization` are new *values* on the existing enum | Operators keep one queue, one resolve flow, one audit trail |
| **`audit_logs` + `audit()` helper** | Classification overrides and promotions are audited in the same transaction as the change | Same rule as every other admin write |
| **Design tokens & components** | `/my-data` uses existing `.card`, `.table`, `.badge`, `.kpi`, `.shell`, `.saved-row` | No second design language |
| **Existing Playwright/axe tooling** | Smoke test extended with the workspace path; a11y run extended with the three authenticated pages | Same commands, same gate |

---

## 4. Improved (existing code changed — each change is listed with its reason)

| # | Change | Reason |
|---|---|---|
| 1 | `internal/api/api.go`: added `Server.Extraction`, mounted `s.MountExtract(r)` | Extension point, additive |
| 2 | `cmd/api/main.go`: wires `extract.Store/Engine/Service` after storage | Exports need the store; API must not extract outside the worker |
| 3 | `cmd/worker/main.go`: extraction step in `runOnce` + `-extract-only` | Schedule reuse; operator debugging |
| 4 | `internal/api/admin.go`: four `/admin/extraction/*` routes mounted inside the existing tiers | No second console surface |
| 5 | **Inspection heuristic rewritten** (`findRepeatingItems`, `suggestFields`) | The first version ranked candidates by raw node count, so a bare `li` beat `article.product_pod`: 75 nav fragments "won" over 20 real records. Now classed-first, quality-filtered (link with text or ≥3 text children), with a selector-precision step (`p.price_color` rather than `[class*=price]`, which returned the wrapper and read "£51.77 In stock Add to basket") |
| 6 | **`Config.Normalise()` derives `canonical_field`/`title_field`/`id_field`** from the field names | A hand-written config without `canonical_field` produced one record per page (every row fell back to the page URL plus a slug) |
| 7 | **RSS/Atom adapter**: default `items_path` (`rss.channel.item`, `feed.entry`, …) and leaf elements become strings instead of `{"#text": …}` | A standard RSS 2.0 feed returned *no items* before this |
| 8 | **JSON/XML adapters**: field-less configs auto-map keys; canonical/title inferred from `url`/`link`/`href`/`title`/`name` | A real API endpoint produced records with no title and no per-record link |
| 9 | **`NextPageURL` off-by-one fixed** (`pagination.max_pages` was ignored entirely; page N+1 could exceed the cap) | A walk configured for 3 pages fetched 4 |
| 10 | **Column de-duplication + density ordering in exports** | CSV/XLSX/PDF had `Title` and `title` side by side, and a field appearing in one row sorted ahead of a field in every row |
| 11 | **Export source URL = the record's own page**, listing page kept as `source_page` | "Source" pointed at the listing page, so the export did not link to the record |
| 12 | **PDF: WinAnsi bytes, width-aware headers, per-column width floors** | £ rendered as `Â£` (UTF-8 leaked into a WinAnsi string); `Category`/`Collected` headers ran into the next column; `2026-12-19 20:50` was split mid-token across three lines |
| 13 | **Download filename** = `tenderradar-<domain>-<timestamp>.<ext>` | `tenderradar-export-…` is anonymous in a downloads folder |
| 14 | `TestExtract` guard made real (see §5.3) — it previously had a comment claiming a rule it did not enforce | A comment is not a control |
| 15 | `web/e2e/smoke.py` + `web/e2e/a11y.py` extended to cover the new signed-in pages | The new UI had no automated check at all |

---

## 5. Newly implemented

### 5.1 Schema (`backend/migrations/0010_universal.sql`, applied)
Seven owner-scoped tables (`web_sites`, `web_site_targets`, `web_jobs`, `web_job_logs`,
`web_records`, `web_record_changes`, `web_exports`), six enums, indexes for the queue paths,
and `ALTER TYPE review_type ADD VALUE 'classification_review'`. `tender_sources` is untouched:
subscriber sites live in their own tables, so the operator/legal gate on sources stays intact.

### 5.2 Collection engine (`backend/internal/extract/`)
- **Website registration** with scheme allowlist and private-host rejection (localhost, RFC1918,
  169.254.169.254 metadata, `file:`, `javascript:`), one registration per domain.
- **Inspection**: fetch once, prefer JSON-LD/feed/JSON/CSV/XML detection, otherwise propose a
  CSS config with fields, pagination and detail hints — and say why. Never activates anything.
- **Multiple listing URLs per site**: each target has its own URL, method, config and version;
  editing a config bumps the version and deactivates it until re-approved.
- **Adapters**: HTML (CSS, detail pages, pagination by `url_template` or `next_link`), JSON
  (path syntax incl. wildcards), RSS/Atom, generic XML, CSV, XLSX (excelize), PDF text layer,
  and manual import (reuses the existing admin import path).
- **Classification** into the 10 categories with confidence + reasons; evidence-free records are
  stored as `pending_classification` and raised as a review — never dropped.
- **Dynamic storage**: `web_records.fields` is JSONB; search, filter, sort and pagination are
  server-side; field-level change history in `web_record_changes`.
- **Jobs**: queued/running/completed/partial_success/failed/cancelled/retrying, attempt
  counters, per-page logs, cancel, retry-by-requeue. `Seen == 0` after a successful fetch is
  recorded as **failed** ("page fetched but no records were extracted"), per the request.
- **Tender routing**: a tender-shaped record from a subscriber site raises a review with
  everything an operator needs; promotion (below) runs the real pipeline.

### 5.3 Guard rails that are actually enforced
- A config can only be run by the scheduler **after approval** (`is_active` + `approved_at`).
- `TestExtract` refuses a switched-off configuration on a live site (it still allows previews
  while the site is `draft`/`ready`/`blocked`, which is when debugging happens).
- Fetches are restricted to the registered domain (`www.` tolerant), so a host in a config cannot
  widen the crawler's reach.
- Promotion refuses an issuer that is not in the directory (`ErrInvalid`), creates the
  `tender_sources` row with `is_enabled = FALSE` and the acting operator as legal reviewer,
  and re-promotion de-duplicates onto the same tender.

### 5.4 Export service (`backend/internal/export/`)
One dependency-free PDF writer (base-14 Helvetica, A4, wrapper/repeated header row/row numbers/
`—` for missing values/empty-set text/`Page N of M`), XLSX through the existing excelize
dependency (frozen header, sized columns), CSV through `encoding/csv`, and a `Generate`
dispatcher. Files land in storage and are served through an owner-checked route with a
`Content-Disposition` filename derived from the domain; the storage key never leaves the server.

### 5.5 HTTP surface (`internal/api/extract.go`, `internal/api/admin_extract.go`)
31 routes: dashboard, sites (CRUD/pause/resume/inspect), targets (CRUD/test/approve/run),
records (list/detail/changes/fields), jobs (list/logs/cancel), exports (create/list/download),
and four operator routes (overview, classification queue, classify, promote). All documented in
`docs/openapi.yaml`, and the contract test now mounts the extraction service so the spec and the
router are compared in both directions.

### 5.6 Web (`web/app/my-data/**`, `web/app/admin/extraction/**`)
`/my-data` (workspace overview with real counts and recent runs), `/my-data/new` (registration
form), `/my-data/{id}` (configurations, inspect form, JSON config editor, test/approve/run,
records table with four chosen field columns, search/filter/sort/pagination, run history, export
files, pause/resume/delete), `/my-data/{id}/record/{rid}` (all fields, provenance, change
history), `/admin/extraction` (scraper overview, records by category, classification queue with
inline classify/promote). A route handler `/api/export-download/{id}` bridges the session cookie
to the authenticated download so the browser never holds a bearer token.

### 5.7 Tests and docs
- `internal/extract/extract_test.go` — classification (5 categories, ambiguity, hint-vs-evidence),
  adapters (HTML/CSV/RSS/JSON), pagination, URL safety, engine dry-run, column ordering.
- `internal/extract/flow_integration_test.go` — **DB-backed end-to-end**: fixture page → 3
  records → 2 classification reviews + 1 unknown-org review → promote → real tender, review
  resolved, re-promotion de-duplicated, re-run idempotent, unknown issuer refused.
- `internal/export/export_test.go` — 60-row PDF (multi-page, repeated headers, `Page N of M`,
  em dash as WinAnsi), empty-set PDF, CSV quoting/order, XLSX header + frozen pane, formats.
- `docs/openapi.yaml` — 31 new operations and 3 schemas.
- This report, plus a `TODO.md` log entry (§0n).

---

## 6. Verification actually performed (commands and results)

| # | Command | Result |
|---|---|---|
| 1 | `go build ./...` · `go vet ./...` · `gofmt -l` | clean |
| 2 | `./scripts/test_db.sh ./...` (whole suite on a database built from migrations) | **all packages ok**: admin, api, auth, catalog, config, connectors, documents, **export**, **extract**, fixtures, ingestion, notify, pipeline, ratelimit, scheduler, sources, storage |
| 3 | Live API smoke (restarted with the new wiring) | `POST /me/sites` 201 · `inspect` → `article.product_pod`, 20 items, `p.price_color` · `POST /sites/{id}/targets` 201 · `POST /targets/{id}/test` → **10 previews**, `£51.77` clean · `approve` 200 · `run` 202 |
| 4 | `worker -extract-only` (real worker binary, real DB, real network) | job `completed`: `pages=1 seen=20 created=20`; second run `seen=20 created=0 skipped=20` (idempotent) |
| 5 | `POST /me/exports` for pdf/csv/xlsx, then download | 201 each; PDF 2 pages with header block, repeated header row, `Page 1 of 2`; CSV 9 columns, no duplicates; XLSX 21×9 with `A2` frozen; `Content-Disposition: tenderradar-books-toscrape-com-….pdf` |
| 6 | Python check of the downloaded files (`pypdf`, `csv`, `openpyxl`) | PDF text extractable, `£` correct, 20 rows; CSV header/row sane; XLSX dimensions and freeze pane correct |
| 7 | `/admin/extraction/overview` with a real admin token | `sites 1 · targets 1 · jobs 2 (2 ok) · records 20 · by_category {product:20} · exports 8` — all from table counts |
| 8 | Browser (curl + cookies, then Playwright) | `/my-data` 200 with site card; `/my-data/{id}` 200 showing 20 records with price/source; `/my-data/{id}/record/{rid}` 200 with provenance; `/admin/extraction` 200 with the KPI row; `/api/export-download/{id}` streams the PDF through the session cookie |
| 9 | `python3 e2e/smoke.py` | **PASS** `search → filter → detail → official link → my data` (signs in through the form, reaches `/my-data`, opens the site, finds all three export buttons and a records table) |
| 10 | `python3 e2e/a11y.py` with an authenticated cookie | **10 pages · 0 violation types**, no serious/critical WCAG 2.1 AA issues, including `/my-data`, `/my-data/new`, `/my-data/{id}`; skip link still lands on `#main-content` |
| 11 | `next build` + `tsc --noEmit` | compiled successfully; new routes listed (`/my-data`, `/my-data/[id]`, `/my-data/[id]/record/[rid]`, `/my-data/new`, `/admin/extraction`, `/api/export-download/[id]`); types clean |

Screenshots: `docs/screenshots/my-data-workspace.png`, `my-data-overview.png`, `admin-scrapers.png`.

### Defects the tests found (all fixed before delivery)

| Found by | Defect |
|---|---|
| Live API | `POST /me/sites` → 500: `inconsistent types deduced for parameter $12` (untyped enum literal in a `CASE`) |
| Live API | `POST /sites/{id}/targets` → 500: `RETURNING` referenced a table alias (`t.`) that does not exist there |
| Unit test | RSS 2.0 feed returned *no items*; JSON without a field list produced records with no title/link |
| Unit test | `pagination.max_pages` silently ignored → the walk fetched one page too many |
| Unit test | HTML config without `canonical_field` produced one record per page instead of one per item |
| Integration test | All tender reviews collapsed into one, because the review was keyed on the *listing* URL; now keyed on the record's own URL |
| Integration test | Promotion did not resolve the review it answered (same root cause) |
| Live export | `£` came out as `Â£` in the PDF; `Title`/`title` duplicated as columns; headers overran their columns; dates split mid-token |
| Live inspection | 75 nav `li` "records" beat 20 real product cards; `price` read "£51.77 In stock Add to basket" |

---

## 7. Still pending (stated plainly)

These are **not** done, and the platform should not be described as if they were.

| # | Not done | Why / what is missing |
|---|---|---|
| 1 | **JavaScript-rendered sites** | `Fetcher.Renderer` is a seam with no implementation. `render_js` returns `ErrNeedsRenderer` (HTTP 400) rather than silently returning an empty page. Needs a headless browser service (Playwright container) behind the existing interface |
| 2 | **PDF sources without a text layer** | `Fetcher.PDF` is a seam. Scanned PDFs need the OCR sidecar wired to it; today they fail with "pdf text extraction is not configured" |
| 3 | **CAPTCHA / login / paywalled pages** | Never attempted, by design. Such sites fail and are reported; there is no bypass anywhere in the code |
| 4 | **Robots.txt semantics for subscriber sites** | `respect_robots` is stored and passed to `sources.Client`, which enforces the *operator* policy. A per-site robots refusal that marks the site `blocked` and tells the owner why is not implemented |
| 5 | ~~Export row cap~~ **Done (batch 2)** | `maxExportRows = 20000` is enforced in `Service.Export`. Over the cap the request is refused with `ExportTooLargeError` → HTTP **422 `export_too_large`** carrying `matched` and `max_rows`; no file and no `web_exports` row are created, because a truncated tender list that looks complete is worse than a refusal. The panel turns that into a "narrow your filters" callout on the site page. Tested in `export_cap_test.go` and `internal/api/api_test.go` |
| 6 | ~~Scheduled retry/backoff for extraction jobs~~ **Done (batch 2)** | Migration `0011_job_retry.sql` adds `web_jobs.next_attempt_at` (partial index on due retries). A *transport* failure (timeout, connection reset, 5xx, 429) is rescheduled 2 → 4 → 8 … min (capped 30) up to 3 attempts; then it is final and only then does the site's failure streak move. A zero-record run, a config error (`ErrInvalid`) and a JS-only page (`ErrNeedsRenderer`) are **never** retried — they are a human's job, and retrying them would hammer the source. Tested in `retry_unit_test.go` and `retry_integration_test.go` |
| 7 | **Per-site concurrency limits** | One job per target (guaranteed by the `ClaimJob` lease), but there is no global cap on how many sites one worker crawls per pass beyond `RunQueued(ctx, 5)` |
| 8 | **Document/attachment extraction from extracted records** | A tender's attachments are only queued for records that reach the tender pipeline; extracted non-tender records do not fetch their links |
| 9 | **Dedup across sites** | Records are de-duplicated within a site (canonical URL + content hash). The same flat listed on two different portals is stored twice |
| 10 | **Supabase / Vercel** | Both apps are enabled for this conversation, but the deployment still targets the local stack (PostgreSQL + Redis + MinIO/local storage). No Supabase schema push, no Vercel deployment was performed or verified, and the existing `storage.Store` interface has no S3/Supabase implementation |
| 11 | **Manual import as an extraction method** | The `manual` method is accepted in the enum and reuses the admin import path, but there is no per-site manual record entry form; manual import stays an operator tool |
| 12 | ~~One flaky test under parallel packages~~ **Fixed (batch 3)** | Two tests in `internal/notify` anchored on "whichever tender is newest / whatever city has a tender" instead of rows they created. `go test ./...` shares one database across packages, so another package's cleanup could delete the anchor between the SELECT and the assertion — the exact CI failure was `a city-wide alert for Rawalpindi matched nothing`. Both tests now insert their own organization, source and published tender (`seedTender`) and delete them afterwards. Verified with the full suite twice, `-shuffle=on`, and `-count=3` on the package. The same class of bug hit `internal/documents` earlier; the report's §7.12 note about `-p 1` is now obsolete as a workaround |

---

### Batch 2 (after the first delivery)

- **CI**: `.github/workflows/ci.yml` — three jobs on every push/PR: backend (`go build`, `go vet`, `gofmt`, full suite against a `postgres:16` + `redis:7` service container via `scripts/test_db.sh`, then the documented `make extract-test` set), web (`npm ci`, `tsc --noEmit`, `next build`), and a compose syntax pass. `scripts/test_db.sh` gained `TEST_DATABASE_APP_URL` (with `{db}`) so it can drive a TCP Postgres as well as the local socket, and its database-name rewrite now keeps scheme, credentials and host intact.
- **Export cap** and **automatic retry/backoff**: see rows 5 and 6 above.
- **First CI run found a real bug, which is now fixed.** `internal/documents` inserted its test source with `legal_reviewed_by = (SELECT id FROM users ORDER BY created_at LIMIT 1)`. On a clean database there is no user, the value is NULL, and `sources_legal_requires_review` rejects the row. It only passed locally because `go test ./...` shares one database and another package had usually created a user first — the same class of order-dependent flake as §7.12, hidden until CI ran the suite on a database nobody had touched. The fixture now creates its own reviewer user and deletes it afterwards; the package passes alone, first, and with `-p 1`.
- Live proof of the retry path on the real stack: a target pointed at a closed port produced `TLS handshake timeout` → job `retrying` with `next_attempt_at = +2m` and "attempt 1 of 3" in `error_message`; forced due, it ran again at `+4m` (attempt 2), and the third attempt landed `failed` with `finished_at` set and the site's `consecutive_failures` at 1.

## 8. How to run it

```bash
# backend
cd backend && go build ./... && go vet ./...
./scripts/test_db.sh ./...                     # throwaway DB, migrations + full suite
go build -o bin/api ./cmd/api && go build -o bin/worker ./cmd/worker

# web
cd web && npx tsc --noEmit && npx next build && npx next start -H 0.0.0.0 -p 3000

# an extraction pass, without waiting for the schedule
cd backend && ./bin/worker -extract-only

# the two gates
cd web && python3 e2e/smoke.py
A11Y_ACCESS_COOKIE=<tr_user_at> A11Y_SITE_ID=<site-uuid> python3 web/e2e/a11y.py
```

Demo accounts and stack details are unchanged: `demo@tenderradar.pk` / `AdminDemo12345!`
(admin), `ops@tenderradar.pk` / `ReviewerPass67890!` (reviewer), `buyer.digest@example.pk` /
`SubscriberPass12345!` (subscriber).
