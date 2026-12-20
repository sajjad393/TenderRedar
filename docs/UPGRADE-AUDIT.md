# Universal Extraction — audit of the existing project

**Date:** 2026-12-19 · **Scope:** enhancement of the existing TenderRadar v1 codebase, not a rebuild.
Everything below comes from reading the repository, not from the specification.

---

## 1. What exists (verified by inspection)

| Area | Reality in the repo |
|---|---|
| Backend | Go 1.26, `chi` router, `pgx` v5, Redis, Prometheus. Entry points: `cmd/api` (HTTP), `cmd/worker` (scheduler + documents + digests), plus `cmd/fixture`, `cmd/setpassword`, `cmd/loadtest`, `cmd/accuracy`. |
| Database | PostgreSQL 16, 9 numbered migrations (`backend/migrations/0001…0009`), `pg_trgm` + FTS, enums for `hq_city`, `notice_type`, `tender_status`, `user_role`, `review_type`. |
| Auth | In-house: argon2id + JWT access/refresh with rotation, `users` table with roles `user|reviewer|admin`, `auth.RequireAuth`, `auth.RequireRole`, `auth.RequireCSRF`. No third-party auth. |
| Fetch layer | `internal/sources`: `Client` (robots, per-host rate limit, gzip, size caps, retries, circuit breaker), `Guard` (SSRF: private/link-local/metadata blocks, redirect re-validation, DNS pinning), `Snapshotter` (raw bytes to storage + `source_documents` index). |
| Connectors | `internal/connectors`: two hand-written adapters (`cda`, `nust`) over `x/net/html`, registered in a static `map[code]TenderSource`. Parsing rules are hard-coded Go, not data. |
| Ingestion | `internal/pipeline` + `internal/ingestion`: normaliser (PKT→UTC dates, enums, currency), scope + geographic eligibility, dedup tiers (external id / reference / title+deadline similarity), versions, change log, review queue. |
| Documents | `internal/documents`: fetch → scan (ClamAV seam) → store content-addressed → text extraction via a Python sidecar (`ocr-worker`, FastAPI-ish on :8090) → signed download URLs. |
| Scheduler | `cmd/worker` single loop, per-source Redis leases (`scheduler/lock.go`), jitter, abandoned-sync reclaim, deadline sweep, retention pruning, digest pass. |
| API | `/api/v1`: catalog (tenders, organizations, categories, sources, stats), documents, alerts (`/me/*`), admin (`/admin/*`), auth. Documented in `docs/openapi.yaml` and pinned by a contract test. |
| Web | Next.js 15 App Router, server components, design tokens in `app/globals.css`, subscriber session (`tr_user_*` cookies, `lib/subscriber-api.ts`), operator console (`app/admin/*`, `lib/admin-api.ts`). |
| Quality | 20+ Go test packages, `web/e2e/smoke.py`, axe/Lighthouse audits, `cmd/loadtest`, a 100-record accuracy set. |

## 2. Requirement-by-requirement status

| Requirement | Status | Existing implementation | Required action |
|---|---|---|---|
| Website registration (user-owned, arbitrary sites) | **Missing** | `tender_sources` is operator-only, seeded by migrations, mutation via `PATCH /api/v1/admin/sources/{code}` and gated by the `sources_legal_requires_review` constraint. Nothing lets a signed-in user register their own site. | **Build** new owner-scoped tables; reuse `users`, roles, CSRF, audit |
| Website inspection / config suggestion | **Missing** | Nothing. | **Build** |
| HTML extraction | **Partial** | `internal/connectors/{cda,nust}.go` + `html.go`: per-portal hand-written `x/net/html` walks. Works, but every new site is a code change and a deploy. | **Improve**: config-driven extractor over the same parser; connectors stay for the tender portals |
| JSON / RSS / XML / CSV / Excel / PDF sources | **Missing** | Only HTML (and documents, which are *downloaded*, never parsed as data). | **Build** adapters |
| JavaScript-rendered sites | **Missing** | Nothing in Go. A Python sidecar already exists for OCR, which is the pattern to copy. | **Build** optional renderer |
| Dynamic fields (unrelated records) | **Missing** | `tenders` is a fixed relational schema by design. `source_sync_logs.metadata` and `admin_reviews.payload` are JSONB, but no per-record flexible store exists. | **Build** `web_records.fields JSONB` |
| Tender classification | **Partial** | `internal/ingestion/classifier.go` maps a *tender* onto one of 10 procurement categories; `notice_type`, `in_v1_scope` decide publication. There is no "is this record a tender at all" decision, because until now everything was a tender. | **Improve**: add a cross-domain classifier that routes tender vs non-tender |
| General data storage | **Missing** | — | **Build** |
| PDF export | **Missing** | `internal/documents` fetches and stores *third-party* PDFs and hands out signed URLs. There is no generator, and no PDF library in `go.mod`. | **Build** first-party exporter over the existing `storage.Store` |
| Scheduler / background jobs | **Complete** | `cmd/worker` loop, Redis lease per source, retries with backoff, circuit breaker, sync logs, cancellation via context, partial-success accounting. | **Reuse**; add one pass step for extraction jobs |
| Admin dashboard | **Complete** (tender-centric) | `internal/admin` + `/api/v1/admin/*` + `app/admin/*` pages: dashboard, reviews, sources, organisations, audit, import. | **Improve**: add extraction overview and classification review |
| Authentication & RBAC | **Complete** | argon2id, JWT + refresh rotation with reuse detection, roles, CSRF double-submit, per-tier rate limits. | **Reuse unchanged** |
| Fetch safety (SSRF, robots, rate, size) | **Complete** | `sources.Guard`, `robots.go`, `ratelimit.go`, `client.go`, plus a security test suite. | **Reuse** for every user-supplied URL |
| Manual import | **Partial** | `admin/import.go`: CSV/JSON of *tenders* into the existing pipeline. | **Reuse** the parser pattern; general imports go through the new engine |
| Dedup & change detection | **Complete** for tenders | `ingestion/dedup.go` (3 tiers + review floor), `tender_versions`, `tender_changes`. | **Reuse** the algorithm; new tables for general records |
| Tender geographic eligibility | **Complete** | `organizations.headquarters_city`, `in_v1_scope`, `unknown_organization` review. | **Reuse unchanged** |
| Frontend workspace for extracted data | **Missing** | Subscriber pages exist (`/alerts`) and are the template: same session helper, same design tokens. | **Build** `/my-data` |
| Export UI (icon/action per dataset) | **Missing** | — | **Build** |
| Tests & docs | **Complete** for existing scope | Go suites, contract test, smoke, a11y, load, accuracy. | **Extend** |

## 3. Architectural conflicts, and the smallest safe change for each

1. **`tender_sources` cannot host user registrations.** It is seeded by migrations, protected by the
   `sources_legal_requires_review` constraint (no source may be enabled without a recorded legal
   reviewer) and consumed by the tender pipeline. Letting subscribers insert rows there would let an
   unvetted site push into the public tender directory and would bypass a legal gate that the spec
   requires. → **New owner-scoped tables**; an admin can promote a registered site into `tender_sources`
   later, reusing the existing procedure.
2. **The worker loop is tender-shaped.** `runOnce` selects due `tender_sources`. → Add one step to the
   same loop that claims due `web_site_targets` under the same Redis locker. No second scheduler, no
   second loop.
3. **`admin_reviews.review_type` has no value for classification.** → `ALTER TYPE … ADD VALUE
   'classification_review'` (additive, non-blocking) and reuse the existing review queue, UI and API.
4. **Storage is content-addressed and keys are opaque.** Exports need ownership checks the signed-URL
   path does not carry. → Store the export via `storage.Store.Put`, serve it through an authenticated
   route that checks the owner, and keep the key opaque.
5. **No PDF library exists.** The prompt says not to add a second export system; there is no first one.
   → One small writer with the base-14 fonts (no dependency), rather than a new framework.

## 4. Plan (phases, mapped to the request's §18)

| # | Phase | Deliverable |
|---|---|---|
| 1 | Audit | this document |
| 2 | Registry | migration `0010`, owner-scoped website + target + job + record + export tables |
| 3 | Engine | `internal/extract`: adapter interface; HTML (CSS selectors), JSON, RSS/XML, CSV, XLSX, PDF-text, optional JS render |
| 4 | Flexible storage | `web_records.fields JSONB` + per-field metadata, record versions, change detection |
| 5 | Workspace | `/my-data`, `/my-data/[id]`, `/my-data/new` on the existing design system and subscriber session |
| 6 | PDF export | `internal/export`: PDF (multi-page, repeated headers, long text), CSV, XLSX; export history |
| 7 | Classification & routing | rule-based classifier → tender pipeline or general store or review queue |
| 8 | Tender integration | tender-classified records reuse `ingestion` + `pipeline`; unknown orgs to review |
| 9 | Scheduler | extraction pass in `cmd/worker`, leases, retries, cancel, pause/resume, health |
| 10 | Adapters | RSS/XML/CSV/XLSX/PDF/JSON adapters + inspect suggestions |
| 11 | Security & performance | guard on every URL, size caps, per-site concurrency, ownership tests |
| 12 | Tests & docs | fixtures, unit + integration tests, README/API docs, final report |

Phases already complete in the existing project (auth, RBAC, fetch safety, tender dedup, tender
eligibility, admin dashboard, scheduler core) are **reused**, not rebuilt.

### 4.1 Delivery status (2026-12-20)

| # | Phase | Status | Where it landed |
|---|---|---|---|
| 1 | Audit | **done** | this document |
| 2 | Registry | **done, migration applied** | `backend/migrations/0010_universal.sql` |
| 3 | Engine | **done** (HTML/JSON/RSS/XML/CSV/XLSX/PDF-text; **JS render is a seam, not implemented**) | `internal/extract/{adapters,inspect,engine}.go` |
| 4 | Flexible storage | **done** | `web_records.fields` JSONB, `web_record_changes` |
| 5 | Workspace | **done** | `web/app/my-data/**` |
| 6 | PDF export | **done** | `internal/export/{pdf,xlsx}.go` |
| 7 | Classification & routing | **done** | `internal/extract/classify.go`, `internal/pipeline/extract_router.go` |
| 8 | Tender integration | **done** (review-gated promotion, not auto-publish) | `internal/admin/extraction.go` |
| 9 | Scheduler | **done for queue/run/pause/cancel; automatic retry-with-backoff is pending** | `cmd/worker` `runOnce` + `-extract-only` |
| 10 | Adapters | **done** | `internal/extract/adapters.go`, `internal/extract/inspect.go` |
| 11 | Security & performance | **done for URL guards, ownership, SSRF, robots plumbing; export row cap and per-site crawl budget are pending** | `service.go`, `fetch.go`, §7 of the report |
| 12 | Tests & docs | **done** | `docs/UPGRADE-REPORT.md`, `internal/{extract,export}/*_test.go`, `docs/openapi.yaml` |

The honest gap list — including the two seams above, OCR for scanned PDFs, cross-site dedup and
the untouched Supabase/Vercel deployment — is `docs/UPGRADE-REPORT.md` §7.
