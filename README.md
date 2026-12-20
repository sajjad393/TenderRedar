# TenderRadar — Postgres-native, local-storage V1 skeleton

Plain **PostgreSQL 16** + **local filesystem storage**. No Supabase, no S3, no MinIO,
no buckets, no cloud credentials.

Decision records:
- [`docs/ADR-0001-postgres-native.md`](docs/ADR-0001-postgres-native.md) — Postgres + own auth instead of Supabase
- [`docs/ADR-0002-local-filesystem-storage.md`](docs/ADR-0002-local-filesystem-storage.md) — documents on local disk instead of object storage

## Layout

```
backend/migrations/     0001_init.sql · 0002_auth.sql · seed/
backend/internal/storage/  local.go · local_test.go   (content-addressed store, tested)
backend/internal/       sources, ingestion, auth, catalog, admin, notify, scheduler … — from spec §2.2
backend/cmd/            api · worker · setpassword (operator recovery)
web/                    Next.js App Router frontend
web/app/admin/          operator console — same API as the site, no DB access
web/app/alerts/         subscriber account: saved notices, alert criteria, unsubscribe
infra/                  Caddyfile · postgres tuning + role bootstrap
scripts/                migrate.sh · backup.sh · restore.sh
docker-compose.yml      local dev stack
docker-compose.prod.yml single-host production stack
```

## Quickstart (local)

```bash
cp .env.example .env
make up          # postgres, redis, api, worker, ocr, web
make migrate     # applies 0001_init.sql, 0002_auth.sql
make seed        # 12 sources (disabled, legal_review_status=pending) + 8 orgs + aliases
make app-psql    # connect as the APP role — verifies grants early
```

`make reset` destroys the database **and** `./data/storage` and rebuilds.

## Document storage — local, content-addressed

Everything the crawler saves lands under `STORAGE_ROOT` (`./data/storage` in dev, the
named volume `storage` in prod):

```
data/storage/
├── raw/{source}/{YYYY}/{MM}/{external_id}/{sha256}.{ext}    # HTML/JSON/PDF snapshots
├── docs/{public_code}/{version_no}/{sha256}.{ext}           # tender documents
└── tmp/                                                     # atomic write staging
```

- **Deduplicated.** Filename *is* the SHA-256, so re-fetching the same page rewrites
  nothing — this is what makes the ingestion pipeline idempotent.
- **Atomic.** Written to `tmp/` → `fsync` → `rename`. A crash never leaves a
  half-written PDF that a parser or a user could serve.
- **Path-safe.** Scraped `external_id`s are untrusted; `Abs()` rejects `..`, absolute
  paths, NUL bytes, and anything that would escape the root.
- **Served signed.** `/files/{path}?exp=...&sig=...` — HMAC-SHA256 over `path|expiry`,
  constant-time verify. Scraped HTML is forced to `attachment` with a `sandbox` CSP.
- **`storage_key` columns** hold the path relative to `STORAGE_ROOT`; still `NULL` when
  `allow_document_copy = FALSE` (the legal gate is unchanged).

Inspect what you've collected:

```bash
make storage       # file count, total bytes, 5 newest objects
find data/storage -name '*.pdf' | head
```

Run the storage tests:

```bash
make test          # go test ./... — dedup, atomicity, traversal, signatures
```

## Build & verify

```bash
make build          # compile backend/bin/api + backend/bin/worker
make test           # go vet + go test ./...
make verify-schema  # SQL smoke tests T1–T10 against the live database
make run-api        # run the API against the local DB on :8080
make docker-build   # build the backend image
./bin/setpassword -email <email> -role admin   # with TD_PASSWORD set: create/reset an operator
```

`GET /health` is liveness only (stays 200 while Postgres is down); `GET /ready` is the
readiness probe that actually pings the database. `/metrics` exposes Prometheus.

## Accuracy, load and browser checks

The three checks behind the spec §10 table. Each one fails loudly rather than
printing a number and moving on.

**Accuracy — 100 hand-labelled records.** 52 are real notices captured from
`cda.gov.pk` and `nust.edu.pk`; 48 are curated to cover the issuer spellings and
date formats those two pages do not contain, and every record says which it is.
Replayed through the real resolver, the real date parser and the real matcher
rule:

| Metric | Result | Target |
|---|---|---|
| Organisation identified | **100%** (100/100) | ≥98% |
| Closing date correct (Pakistan day) | **100%** (49/49 that state one) | ≥99% |
| No published date left unset rather than guessed | **100%** (51/51) | 100% |
| Records wrongly merged | **0%** (0/100) | <2% |
| Original link preserved byte for byte | **100%** (100/100) | 100% |

```bash
make accuracy      # go run ./cmd/accuracy -fail-on-thresholds
```

The full write-up, including what the set found (four real date defects) and why
it is a development set rather than a held-out one, is in
[`docs/ACCURACY.md`](docs/ACCURACY.md); the records and labels are in
`backend/tests/accuracy/`.

**Load — 50 req/s at p95 < 300 ms.** Measured open-loop on a single host with
`backend/cmd/loadtest`; the canonical CI script is `tests/load/tenders.js` (k6).

| Run | p50 | p95 | p99 | Errors |
|---|---|---|---|---|
| One repeated URL, 50 rps, 20 s | 1 ms | **1 ms** | 2 ms | 0 / 999 |
| Every request a cache miss (`-jitter`) | 1 ms | **2 ms** | 2 ms | 0 / 999 |

Uncached p95 is ~2 ms against a 300 ms budget. The dataset is nine tenders, so
this says "the API is not the bottleneck at V1 scale", not "this scales
forever". Against the *public* tier a 50 rps burst is 100% `429` — by design
(§6.4, 120/min per address) — which is what `tests/load/ratelimit.js` asserts.
Details and caveats: [`docs/LOAD.md`](docs/LOAD.md).

**Accessibility & Lighthouse.** axe-core over seven pages at WCAG 2.0/2.1/2.2
A+AA finds **0 violations**; Lighthouse on mobile with a simulated Slow 4G
throttle scores **≥98 performance, 100 accessibility, 100 SEO** on the four pages
a bidder uses (median of three runs, worst run printed alongside). Nine real
defects were found and fixed, including a contrast badge at 3.8:1, colour-only
inline links, and `<meta description>` being streamed after `</body>` — invisible
to a browser, fatal to an unfurler.

```bash
make a11y-deps && make a11y && make lighthouse
```

What was wrong and why: [`docs/ACCESSIBILITY.md`](docs/ACCESSIBILITY.md).

**Browser smoke test.** Search → filter → detail → official link, with the
`TR-\d{6}` URL, the canonical `<link>` and the allow-listed portal host checked,
and any console error treated as a failure:

```bash
make e2e           # web/e2e/smoke.py, Playwright, ~5 s
```

## Auth (replaces Supabase Auth)

Built in-house, in our own tables — no third-party auth service.

| Endpoint | Notes |
|---|---|
| `POST /api/v1/auth/register` | argon2id (64 MiB, t=3, p=2), min 10 chars, email normalised |
| `POST /api/v1/auth/login` | 15-min access JWT + 30-day rotating refresh token in an `HttpOnly; SameSite=Lax` cookie |
| `POST /api/v1/auth/refresh` | rotation; **replaying a used token revokes the whole family** (theft detection) |
| `POST /api/v1/auth/logout` · `/logout-all` | single session / every session |
| `GET /api/v1/auth/me` | requires `Authorization: Bearer <access>` |
| `POST /api/v1/auth/forgot-password` | always `202` with the same body — whether or not the address has an account |
| `POST /api/v1/auth/reset-password` | single-use token, 30-minute life; a weak password does **not** burn the link |

Cookie-authenticated mutations are protected by CSRF double-submit (`tr_csrf` + `X-CSRF-Token`).
Login is throttled per email **and** per IP (5 failures / 15 min → 429).

**Password reset.** Only the SHA-256 of a reset token is stored, so a database dump cannot be
replayed as a working link. The token is consumed by a single `UPDATE … WHERE used_at IS NULL
AND expires_at > now() RETURNING user_id`, which is what makes it single-use under concurrency —
a read-then-write pair would let a stolen link and its owner both succeed. Requesting a second
link retires the first, and completing a reset revokes every refresh token for the user, because
a reset is usually the answer to somebody else having the old password. The mail goes out through
the same SMTP transport as the digests (`internal/notify`), and a mail failure is logged for the
operator while the response stays a neutral `202` — the endpoint must not become a way to ask
"does this person have an account?".

```bash
TEST_DATABASE_URL="$APP_URL" go test ./internal/auth -run TestPg -v   # live-DB auth tests
```

### Operator accounts

Nobody can email a password reset to a single-tenant self-hosted install, so recovery
is a command, not a web flow:

```bash
# create the first admin (a new host has no operator at all), or reset one
TD_PASSWORD='a-long-passphrase' ./bin/setpassword -email demo@tenderradar.pk -role admin
TD_PASSWORD='another-passphrase' ./bin/setpassword -email ops@tenderradar.pk -role reviewer
```

It needs only `DATABASE_URL` — no `JWT_SECRET`, no storage key — because it has to work
exactly when the rest of the configuration is missing or being rotated. `TD_PASSWORD`
exists so the tool can be driven from a deploy script without the password landing in
shell history or `ps`. With `-role` and an unknown email it creates the account;
without it, it resets the password and revokes every existing session. The demo seed account is
`demo@tenderradar.pk` / `AdminDemo12345!` (role `admin`) — **change it before the
host is reachable from the internet.**

There is also a demo *subscriber* for the alerts feature: `buyer.digest@example.pk` /
`SubscriberPass12345!` — it has two saved notices and a rule for `water` in Islamabad, so
`./bin/worker -digests-only` produces a real email immediately (Mailpit shows it on `:8025`).
Quiet hours are on for it, as they are by default, so at night the digest is held until morning.

## Web app

```bash
cd web && npm install
npm run dev        # http://localhost:3000 (talks to the API over API_INTERNAL_URL)
npm run build && npm start
```

Pages are server-rendered and call the Go API server-side, so there is no CORS hop and no token in
the browser. Everything on the site is live data from the ingestion pipeline:

| Route | Contents |
|---|---|
| `/` | KPIs (published / open / closing in 72h / new in 24h / organisations), latest notices, platform status |
| `/login` | Public sign-in **and** sign-up in one card; tokens live in the reader's own cookies, separate from the console's |
| `/alerts` | Saved notices with a countdown, alert criteria, cadence, and a "send me a test digest" button |
| `/alerts/unsubscribe` | The landing page behind every emailed unsubscribe link; confirms before acting, needs no session |
| `/tenders` | Debounced search box (prefix, reference-number and typo tolerant), removable filter chips, facet counts, deadline rows, pagination, canonical redirects |
| `/tenders/[code]` | Full record, HQ badge vs project location, deadline with its precision, provenance per portal, documents, change history, “View Official Notice ↗”, mandatory disclaimer, BreadcrumbList JSON-LD |
| `/organizations`, `/organizations/[slug]` | V1-approved issuers and their tenders |
| `/sources` | Transparency list: legal review status, last verification, tender count |
| `/sitemap.xml`, `/robots.txt` | Only non-empty pages are listed; `/api/` is disallowed |
| `/tenders/[key]/opengraph-image` | Share card rendered from the same API the page is: title, issuer, deadline in PKT |

## Operator console (`/admin`)

`web/app/admin/**` is the console the review queue is worked from. It is a client of the
**same** public API the site uses — `web/lib/admin-api.ts` is the only way into the backend,
there is no Postgres driver, no SQL and no bypass in `web/` (spec §6.5). Every admin page is
`noindex, nofollow` and sits behind a session; an unauthenticated request is 307'd to
`/admin/login`.

| Route | What an operator does there |
|---|---|
| `/admin` | KPIs: open reviews by type, sources enabled vs due, documents pending/OCR-failed, storage bytes, last sync failure per source |
| `/admin/reviews` | The queue, filtered by status/type. Each row renders a form for its own review type — a date picker for `missing_closing_date`, an organisation picker for `unknown_organization`, a free-text payload for the rest — plus a **required** resolution note |
| `/admin/sources` | Enable/disable a source, set hosting + legal-review status and copy permission, and “Sync now” (which enqueues exactly one request per source, however many times it is clicked) |
| `/admin/organizations` | Approved issuers and their aliases; adding an alias is how a new spelling starts matching an existing issuer |
| `/admin/import` | Upload a CSV/JSON tender batch, see the per-row report (created / updated / rejected + reasons), and the run history read back from the audit log |
| `/admin/login` | Email + password against `/auth/login`; the access token and refresh token live in `HttpOnly` cookies that only the Next server can read |

Because the browser never holds a token, all mutations are Next **server actions** — the
session cookies are read on the server and the call to the Go API happens there, with one
automatic refresh-and-retry when the 15-minute access token has expired.

Screenshots (live data, taken from the running stack):

| Dashboard | Review queue |
|---|---|
| ![Admin dashboard](docs/screenshots/admin-dashboard.png) | ![Review queue](docs/screenshots/admin-reviews.png) |

| Sources | Import |
|---|---|
| ![Sources](docs/screenshots/admin-sources.png) | ![Import](docs/screenshots/admin-import.png) |

## Public API (v1)

Base path `/api/v1`. Everything is cacheable public data; validation runs before any query.

| Endpoint | Notes |
|---|---|
| `GET /tenders` | `q`, `org_id`, `org_slug`, `hq_city`, `project_location`, `category`, `type`, `status`, `source`, `pub_from`, `pub_to`, `close_from`, `close_to`, `sort` (`newest`/`closing_soon`), `page`, `limit` (≤50), `cursor` → `{items, facets, page, limit, has_more, next_cursor}` |
| `GET /tenders/{codeOrSlug}` | Full record: `sources[]`, `documents[]`, `changes[]`, `parent_tender`, `closing_timezone`, `current_version` |
| `GET /organizations`, `/organizations/{slug}` | V1-approved issuers with live counts, aliases, official links |
| `GET /categories` | Standard taxonomy with active counts |
| `GET /sources` | Public transparency list (legal status, last verification, tender count) |
| `GET /stats` | Home-page KPIs |
| `GET /documents/{id}/url` | Signed download link, or the source URL with a `reason` when we may not host the file (spec §5.4) |
| `GET /me/saved` · `PUT`/`DELETE /me/saved/{code}` | The subscriber's bookmarks; 201 on first save, 200 on repeat, 204 then 404 on delete |
| `GET`/`PUT /me/preferences` | Alert criteria, cadence, quiet hours. Unknown category/org ids are rejected rather than stored |
| `POST /me/preferences/test` | Mails the real digest immediately (30-day window) — the answer to "did my alerts save?" |
| `POST /unsubscribe` · `GET /unsubscribe/{token}` | **No session required**: the signed token is the credential. Idempotent, and a forged token is a 404 |
| `POST /email/events` | Provider webhook for bounces/complaints (shared secret). Replays are deduped by `provider_id` |
| `GET /files/{key}?exp=&sig=` | Serves a stored document for a valid signature only (HMAC, TTL-bound, `nosniff`) |
| `GET /health`, `/ready` | Also at the root, for load balancers |

### How search works

`q` is not a LIKE over the title. One predicate has three jobs, because each covers what the
others miss:

| Input | What answers it |
|---|---|
| `tanks`, `storm drain`, `rehab` | A `tsquery` built from the words as **prefix terms** (`tank:*`), run twice — once with the `simple` dictionary (the vector's own, which preserves Urdu and proper nouns) and once with `english`, so plurals and inflections still match |
| `CDA/PROC/2026/9002`, `sector g10` | A **flattened** comparison (`regexp_replace(…, '[^a-z0-9]+', '')`), indexed with `pg_trgm` in `0007_search.sql`, so punctuation cannot decide whether a notice exists |
| `watr`, `apartmnts` | Trigram similarity **word by word** — and only after a strict search returned nothing, so the loose match never makes an ordinary search sloppy |

Ordering is relevance (`ts_rank_cd`, title beats description) unless the caller asks for
`sort=closing_soon`; a page whose only ordering is "newest" is a filter, not a search. The response
carries `relaxed: true` when the results are near misses, and the page says so rather than pretending
it matched. Search is covered by a 10-case table plus ranking and fallback tests in
`internal/catalog/repo_test.go`.

On the client, the search box is debounced into the URL (350 ms, no submit button), keeps every other
filter, and the active filters are shown as individually removable chips. `/tenders` also
canonicalises: `?category=&sort=relevance&limit=20` redirects once to `?q=water`, so a shared link and
the cache agree on what the page is.

| Search results | A typo, forgiven |
|---|---|
| ![Search results](docs/screenshots/search-results.png) | ![Near match](docs/screenshots/search-near-match.png) |

### Caching and rate limits (spec §6.4)

Public reads carry `Cache-Control: public, max-age=…, s-maxage=…, stale-while-revalidate=30` and a
strong `ETag` derived from the response bytes, so a client that already has a tender revalidates
for **304 with no body**:

```bash
ETAG=$(curl -sD - -o /dev/null localhost:8080/api/v1/tenders/TR-000733 | awk -F': ' 'tolower($1)=="etag"{print $2}' | tr -d '\r')
curl -s -o /dev/null -w '%{http_code}\n' -H "If-None-Match: $ETAG" \
  localhost:8080/api/v1/tenders/TR-000733        # 304
```

Requests are counted per client per minute in **Redis**, so two API replicas cannot each hand
out the full budget:

| Tier | Scope | Default | Env |
|---|---|---|---|
| `public` | `/tenders`, `/organizations`, `/categories`, `/sources`, `/stats`, `/documents` | 120/min | `RATE_LIMIT_PUBLIC_RPM` |
| `auth` | `/auth/*` (on top of the per-email/IP login throttle) | 20/min | `RATE_LIMIT_AUTH_RPM` |
| `admin` | `/admin/*` | 300/min | `RATE_LIMIT_ADMIN_RPM` |

* Identity is `X-API-Key` when presented, otherwise the client address. Behind the bundled Caddy
  set `RATE_LIMIT_TRUST_FORWARDED=true`; leave it off if the API is directly reachable, because
  anyone can forge `X-Forwarded-For` and mint a fresh budget per request.
* **Fail-open.** If Redis is unreachable the request is served and a warning is logged — losing
  the limiter must not take the site down. `tenderradar_rate_limited_total{tier}` counts refusals.
* **First-party exemption.** Every page render calls the API from the web server's single address,
  so the Next server sends `X-Internal-Token: $INTERNAL_API_TOKEN` and skips the tiers entirely.
  Without it the site rations one visitor's budget for everyone and starts saying “the catalogue is
  unavailable” — which is exactly what happened before this was added.

A refusal is `429` with `Retry-After`, `X-RateLimit-Limit/Remaining/Policy`, `Cache-Control: no-store`
and `{"error":"rate_limited","retry_after":n}`.

Rules that hold across the whole surface:

* One visibility predicate — `is_published AND in_v1_scope AND notice_type NOT IN ('auction','job','other')` — is shared by every query, so search, detail, facets and the sitemap can never disagree.
* `hq_city` reads `organizations.headquarters_city`; `project_location` is only ever an informational field, never a filter that decides V1 scope.
* `sort=closing_soon` uses keyset pagination on `(closing_date, id)` and excludes deadlines that already passed.
* Errors: `400 {error:"invalid_parameter", field, reason}`, `404 {error:"not_found"}`, `503` only when the read model is unavailable.

The web app never touches Postgres: every page is server-rendered through this API.

## Admin API (v1)

Under `/api/v1/admin`, same JWT as the rest of the surface, split by role: `reviewer` may read
the dashboard/queue/audit and resolve a review; everything that changes how the product
behaves (sources, organisations, merge, import) needs `admin`.

| Endpoint | Role | Notes |
|---|---|---|
| `GET /admin/dashboard` | reviewer | Queue-by-type, source health, document backlog, storage bytes |
| `GET /admin/reviews?status=&type=&limit=` | reviewer | Oldest-first queue; unknown `type` is a 400, not a 500 |
| `POST /admin/reviews/{id}/resolve` | reviewer | `{action: approve\|reject\|resolve\|ignore, note, closing_date?, organization_id?, payload?}` — the note is required, the second resolve of the same review is a 409 |
| `GET /admin/audit` | reviewer | Who did what, from `admin_audit_log` |
| `GET /admin/sources` · `PATCH /admin/sources/{code}` | admin | `is_enabled`, `hosting_status`, `legal_review_status`, `allow_document_copy` |
| `POST /admin/sources/{code}/sync` | admin | 202 + `request_id`; **idempotent** — a repeated click returns the row already queued |
| `GET /admin/sync-logs?source=` | admin | Per-source run history |
| `GET /admin/organizations` · `PATCH /admin/organizations/{slug}` | admin | Approve an issuer, edit its links |
| `POST /admin/organizations/{slug}/aliases` · `DELETE …/aliases?alias=` | admin | Alias management |
| `POST /admin/tenders/merge` | admin | `{loser, target, note}` — repoints source links/documents/changes, then keeps the loser's public code as a **301** to the survivor so a link already cited in a bid document still resolves |
| `POST /admin/import?format=csv\|json&filename=` | admin | Batch load; **201** all clean, **207** partial with `rows[{row, action\|errors, public_code, warnings}]`, **400** on an unknown header |

Dates from an operator arrive as local wall-clock (`datetime-local` posts `2027-01-20T11:00`);
they are read as Pakistan time and stored as UTC. Every mutating call writes an `admin_audit_log`
row naming the operator, so the import history and the review trail are the same record.

## Documents & text extraction

**Every download is an attachment.** The file's type comes from its first bytes, not from the
extension the portal gave it (a PDF served from a `.html` endpoint is stored — and served — as a
PDF), every response carries `X-Content-Type-Options: nosniff`, and text types additionally get a
sandbox CSP. Nothing scraped from somebody else's server is ever rendered as a page on our origin.
The crawler applies the same rule to what it fetches: a declared `Content-Type` is treated as a
claim, and bytes that smell like a PDF, zip or image override it.

Every notice PDF a source links to goes through one path. It is deliberately
split in two, because downloading and OCRing a scan is orders of magnitude
slower than parsing a listing page:

```
sync pass                                  document pass
─────────                                  ─────────────
listing page ─▶ tender upsert ─▶ queue  ─▶ fetch ─▶ hash ─▶ scan ─▶ store? ─▶ extract text ─▶ deadline?
   (fast, stays fast)                     (tender_documents rows, retried ≤3×)
```

**The queue.** `pipeline.Runner.Sync` never downloads a PDF. It records each
link in `tender_documents` (`fetch_status='pending'`) and moves on. `worker
-documents-only` (or the tail of every scheduled pass) drains that queue:
`documents.Service.ProcessPending` takes the oldest `DOCUMENTS_PER_PASS` rows
whose `fetch_attempts < 3`. A dead link therefore costs three attempts, not
forever; a transient outage is retried.

**Four gates, in order.**

1. **Type** — only PDF, HTML, plain text and JPEG/PNG/TIFF are accepted. A
   `.zip`, `.exe` or `.mp4` link is recorded as unsupported and never stored.
2. **Copy permission** — `tender_sources.allow_document_copy`. When false we
   keep the link and the SHA-256 and store no bytes at all (`storage_key` stays
   NULL). Linking is always allowed; hosting is a legal decision per source.
3. **Malware** — clamd `INSTREAM` before anything else touches the file. A
   verdict of `FOUND` quarantines it (bytes deleted, signature recorded), and a
   scanner that is *unreachable* is not treated as "clean": the row stays
   `pending` and no copy is kept.
4. **Text** — only a document that passed the gates is parsed.

**Text extraction is a sidecar** (`ocr-worker/`, spec §5.3). `POST /extract`
returns `{text, pages, engine, chars, needs_raster, reason}`. Engine order is
pdfplumber → pypdf → `pdftotext` for the text layer, then `pdftoppm` + tesseract
(`eng`, `urd`) for scans. The Go side talks to it over HTTP and treats any
failure as `ocr_status='unavailable'`.

**Deadlines from text.** `ingestion.ExtractDeadline` looks for the wordings
Pakistani notices actually use ("Last date for submission of bids", "Closing
Date & Time", "آخری تاریخ", …), parses the date in `Asia/Karachi`, and refuses
lines that mention extensions, cancellations or the *previous* date. It only
ever *fills a NULL* closing date, and records a `tender_changes` row when it
does. If the source already published a structured date and the extracted text
disagrees by more than 12 hours, the date is left alone and a
`conflicting_amendment` review is queued for a human.

**What we do not do.** CDA publishes its notices as image-only scans (0
extractable characters — verified against all three sample PDFs). Without an
OCR engine those tenders keep `closing_date = NULL`, `closing_precision =
'unknown'`, and each one raises a `missing_closing_date` review. There is no
code path that writes a guessed date, and the test suite asserts that
(`TestDocumentPipelineImageOnlyScanQueuesReview`).

### Running it locally

```bash
cd ocr-worker && pip install -r requirements.txt
PORT=8090 python3 worker.py          # reports degraded when tesseract is absent

cd ../backend
OCR_SERVICE_URL=http://127.0.0.1:8090 DOCUMENTS_PER_PASS=25 ./bin/worker -documents-only
```

Tests use two committed fixtures in `ocr-worker/testdata/`: a notice with a real
text layer (454 characters) and the same notice rasterised into a scan (0
characters). `make_fixtures.py` regenerates them; the tests themselves need no
Python.

Without `CLAMAV_ADDR` nothing is served (fail closed). The only escape hatch is
`ALLOW_UNSCANNED_DOCUMENTS=true`, which is rejected outside `ENV=development`
and even then marks files `scan_status='skipped'` rather than `clean`.

## Alerts, saved notices and email digests

A reader can create an account at `/login`, bookmark notices with one button, and set alert criteria at
`/alerts`. The digest is built from the same SQL the site reads (`matching_tenders()`), so what a
subscriber is promised on the page is what the email actually contains.

| Concern | How it is handled |
|---|---|
| "Did I miss anything?" | Criteria within one field are OR-ed, fields are AND-ed, and a rule with **no** criteria matches nothing — never "send me the whole country". Saved notices closing within seven days are always included |
| Sending twice | A digest is a row in `notification_deliveries` under a unique `(preference, period_start, period_end)`: a retry, a restart or a second worker physically cannot mail twice |
| A crash mid-send | Queue and send are separate phases. Sender claims use a `'sending'` status + `SKIP LOCKED`, and a claim older than 15 minutes returns to the queue |
| Timing | A fixed clock boundary (09:00 PKT daily, Monday 09:00 weekly), not "24 h since the last run", so a late worker cannot shift the idempotency key. Quiet hours (21:00–07:00) **hold** a digest until morning rather than dropping it |
| Unsubscribing | The link in the email is an HMAC token with an expiry — it works with no session, no cookie and no JavaScript. `List-Unsubscribe` + `List-Unsubscribe-Post` give Gmail and Outlook their own one-click button. The landing page confirms rather than acting on `GET`, because mail scanners follow every link |
| Bounces and complaints | `POST /api/v1/email/events` (shared secret) records the event and suppresses the address; a `550` during send does the same. Suppression is re-checked at send time, so a bounce that arrives after queueing still stops the mail |
| No mail server | The queue still fills, nothing is marked sent, and the attempt counter is untouched. Turning SMTP on later sends what was waiting |

```bash
# Local: Mailpit (docker compose) instead of a real mail server
docker compose up -d mailpit        # SMTP :1025, web UI :8025
SMTP_ADDR=localhost:1025 ./bin/worker -digests-only
# Production: SMTP_ADDR=smtp.example.com:587, SMTP_REQUIRE_TLS=true
```

The worker runs the digest stage inside every pass (it is one indexed query when nothing is due), and
`-digests-only` runs it alone. `scripts/smtp_sink.py` is a dependency-free SMTP sink used to verify the
bounce path locally without a mail server.

| The account page | The bookmark button on a notice |
|---|---|
| ![My alerts](docs/screenshots/alerts-account.png) | ![Saved](docs/screenshots/alerts-save-button.png) |

| Signing in | Unsubscribed from an emailed link |
|---|---|
| ![Login](docs/screenshots/alerts-login.png) | ![Unsubscribed](docs/screenshots/alerts-unsubscribe-done.png) |

| Requesting a reset link | Choosing a new password |
|---|---|
| ![Forgot password](docs/screenshots/forgot-password-sent.png) | ![Reset password](docs/screenshots/reset-password.png) |

## Worker & scheduling

One pass is: reclaim what a dead worker left behind → honour operator "sync now" requests → close
tenders whose deadline passed → queue re-checks for notices nobody has verified recently → sync the
sources that are due → drain the document queue → prune documents past their retention window. It
runs immediately on start, then every 30 s plus 0–5 s of jitter so a fleet of replicas does not wake
in lockstep.

```bash
./bin/worker                    # the loop
./bin/worker -once              # one pass, then exit (CI / cron)
./bin/worker -maintenance-only  # bookkeeping only, no crawling
./bin/worker -documents-only    # just the document queue
./bin/worker -digests-only      # queue and send email digests, then exit
```

| Concern | How it is handled |
|---|---|
| Two workers, one portal | A lease per source: `SET NX PX` in Redis, renewed every TTL/3 while the crawl runs, released only by its owner (a Lua compare-and-delete, so a stale worker cannot free a peer's lease). Without `REDIS_URL` the same code runs with a process-local lease and says so |
| Killed mid-crawl (`kill -9`) | A `running` row is written **before** the crawl, with a `worker_id`. The next pass closes anything older than 45 minutes as `abandoned` |
| `SIGTERM` mid-crawl | The pass has its own context with the shutdown budget: it finishes the source, closes the log with the real outcome, releases the lease, then exits 0 |
| A portal that keeps failing | After 5 consecutive failures the source is no longer scheduled; it is **probed** once every 30 minutes. A successful probe clears `consecutive_failures` and puts it back on its normal interval |
| A deadline that passed | Closed without any network call — time is the source of truth — with an hour of grace for date-only deadlines, and a `tender_changes` row recording the transition |
| Retention | `retention_until` on `source_documents` or `tender_documents` past its window → row deleted, then the file. Staging files abandoned in `tmp/` are swept too |

Queue decision (spec §8.2 asked for Redis streams or asynq): **neither**. The document queue from
Phase 5 is already durable in Postgres with a retry ceiling, so a second queue would mean two sources
of truth; a `recheck` job is a `sync_requests` row, which reuses the operator path and its dedupe
index. Redis is used where it is genuinely the right tool: the source lease and the rate limiter.

## Ingestion pipeline

```
connector.Fetch ──► sources.Client ──► Parse ──► Normalise ──► Scope/Classify ──► Dedup ──► Postgres
                     (SSRF guard,      (golden      (PKT→UTC,    (auction/job      (tier 1–4,
                      robots, rate      fixtures)    money,       excluded,         0.98/0.90
                      limit, breaker,                precision)   HQ-only scope)    auto-merge)
                      size cap)
```

* `backend/internal/sources` — the only way anything is fetched: SSRF guard, RFC 9309 robots,
  per-host token bucket, circuit breaker, retry/backoff, gzip decoded **under** the size cap.
* `backend/internal/connectors` — one thin adapter per portal (`cda`, `nust`), each with a
  checked-in HTML fixture and a golden JSON file: `go test ./internal/connectors -update`.
* `backend/internal/ingestion` — dates, classifier, scope gate, organisation resolver, dedup
  tiers, versioning and the `source_sync_logs` writer.
* `backend/internal/pipeline` — orchestrates one source pass and reports counts.

Run one pass:

```bash
cd backend
./bin/worker -once            # asks sources_due_for_sync(10), syncs what has a connector
TR_LIVE_TESTS=1 go test ./internal/connectors/ -run TestLive -v   # hit the real portals
```

A source is only polled when `legal_review_status` is `approved`/`restricted_links_only`,
`is_enabled` is true and a human has recorded `legal_reviewed_by` + `legal_reviewed_at`.
Live portal findings are in `docs/SOURCE-AUDIT-2026-12.md`.

## Migrations

```bash
make migrate       # apply pending
make status        # show applied + timestamps
```
Forward-only and checksum-guarded: editing an applied file aborts the run — add a new
numbered file instead.

| File | Adds |
|---|---|
| `0001_init.sql` | Every core table, enum and index |
| `0002_auth.sql` | Self-hosted auth (ADR-0001): users, sessions, refresh tokens |
| `0003_gaps.sql` | Constraints the spec implies: legal review needs a reviewer, retention, and the rest |
| `0004_documents.sql` | `(tender_id, original_url, version_no)` natural key + status CHECKs (Phase 5) |
| `0005_document_attempts.sql` | `fetch_attempts` / `ocr_attempts` so the document queue retries and then stops |
| `0006_admin.sql` | Operator surface: `tenders.merged_into_id/merged_at`, `sync_requests` (with a partial unique index that collapses duplicate “sync now” clicks), `import_runs` |
| `0007_search.sql` | Flattened trigram indexes so punctuation and spacing cannot hide a notice |
| `0008_scheduler.sql` | Breaker recovery probe (`last_failure_at`), `source_sync_logs.worker_id`, `tender_documents.retention_until` |
| `0009_alerts.sql` | Claim/attempt columns on `notification_deliveries`, `email_suppressions` + `email_events`, one preference per user, and the `matching_tenders()` matcher |

## Backups — database *and* files

```bash
make backup         # pg_dump + storage tar.gz -> ./data/backups (checksummed, pruned)
make restore-drill  # restores newest backup into tenderradar_restore, then drops it
```

`restore.sh` restores the DB and, by timestamp, the matching `storage-*.tar.gz`
(`--no-files` for DB only). Run the drill monthly — a backup you have never restored
is not a backup.

> **The one thing to fix before beta:** `data/backups` sits on the same disk as the
> database. Sync it off-host nightly (`rsync`/`rclone`). See ADR-0002 §5.

## Production (single host)

```bash
cp .env.example .env    # DB_*, JWT_SECRET, STORAGE_SIGN_KEY, DOMAIN, SMTP_*
docker compose -f docker-compose.prod.yml up -d --build
./scripts/migrate.sh
```

Postgres publishes **no host port**; only Caddy (80/443) is public. `storage` is a named
volume shared by api, worker, ocr-worker and the read-only backup job.

## Where the spec was tightened

- `search_vector` uses `simple` + `unaccent` for titles/refs/offices (Urdu and proper
  nouns survive) and `english` stemming only for prose.
- `normalized_reference` is computed by trigger — the dedup's 1.00 auto-merge depends
  on it being deterministic.
- `public_code` defaults from `tender_public_code_seq` (`TR-000001`).
- FTS/trgm/OCR/ClamAV-queue indexes are partial, so they stay small.
- `v_public_tenders` excludes auctions/jobs/other at the view level — no caller can
  leak an auction into the directory by forgetting a `WHERE`.
- `sources_due_for_sync()` refuses sources pending legal review, and treats a tripped
  circuit breaker (5 consecutive failures) as a *probe* every 30 minutes rather than a
  permanent block — a portal that had one bad afternoon must not need a human to recover.
- Alert rules are matched by a database function (`matching_tenders()`) rather than in Go: the
  account page can then show what a rule *would* send without reimplementing the predicate, and one
  test covers both.
- A digest window is a fixed clock boundary (09:00 PKT), not "since the last run" — a restarted
  worker must not be able to invent a second window and mail twice.
- No mail transport means **nothing is marked sent**: the queue keeps its rows and its attempts, and
  `SMTP_ADDR` arriving later sends what was waiting.
- **Decisions taken by the operator, not the spec:** digests ship as **email** (Phase 9 as
  written, not cut) — which is what the public login and saved tenders were built for; and the job
  queue stays in Postgres rather than Redis streams/asynq (§8.2) because Phase 5 already built a
  durable one. Redis does the two things it is actually better at: the per-source lease and the
  rate limiter.
