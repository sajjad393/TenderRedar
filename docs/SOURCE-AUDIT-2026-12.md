# Source audit — verified 2026-12-19

This is the Phase 3.6 reality check: every claim below was verified live from the
build environment today, not carried over from the original audit. Portals change
silently, so the table records exactly what the connector depends on and how it
fails when the dependency breaks.

| Source | Code | Status today | What the connector depends on | Failure mode if markup changes |
|---|---|---|---|---|
| Capital Development Authority | `cda` | **Working**, 38 rows in a 30-day window, 775 rows on the page | `https://www.cda.gov.pk/tenders` returns one static HTML page; each notice is a `<li class="list-group-item">` with `<strong>title</strong>`, `<small>publication date</small>` and one or two anchors (detail page `/tenders/<slug>`, PDF `/storage/public_notices/<hash>.pdf`) | `ParseCDAListing` returns "no list-group-item rows found" → the source is marked failing and the circuit breaker stops hammering it |
| NUST | `nust` | **Working**, 4 rows | `https://nust.edu.pk/tender/tenders-at-nust-campus-quetta/` renders a table with `Description of Work`, `Old Closing Date/Time`, `New Closing Date/Time`; cells look like `18 March 2020 at 1430 hours/1500 hours` | column mapping is by header text, so a reorder is safe; a missing "new closing" header raises an explicit error |
| PPRA EPMS | `epms` | **Blocked** — `https://epms.ppra.gov.pk/` is a login shell (`Login - PPRA e-Publish & Monitoring System`); the listing is behind authentication | requires agency credentials and an API contract | not implemented; keep `legal_review_status = pending` until credentials and terms exist |
| PIMS | `pims` | **Blocked** — `/tenders.aspx` returns 404 | n/a | n/a |
| RDA | `rda` | **Unreachable** — `https://www.rda.gov.pk/` does not resolve from the build environment | n/a | retry from the production host before onboarding |
| MCI / RCB | `mci`, `rcb` | **Unreachable** — `www.mci.gov.pk`, `www.rcb.gov.pk` do not resolve | n/a | ditto |
| FJWU | `fjwu` | Reachable (`/tenders`, 12 KB) but **no structured listing** — no table, notices are PDFs only | would need PDF text extraction (Phase 5/OCR) | deferred |
| Punjab e-Procurement / EPADS | `punjab_eproc`, `punjab_epads` | **Not audited yet** (ASP.NET post-backs; needs a real session) | `ViewTender.aspx` detail pattern | deferred to Phase 7 |

## Politeness observed

* `https://www.cda.gov.pk/robots.txt` → `User-agent: *` / `Disallow:` (empty) — crawling allowed.
* Every request goes through `sources.Client`: `TenderRadarBot/1.0 (+https://tenderradar.pk/bot)`,
  10 requests/min per host with burst 2, 45 s timeout, 25 MiB cap, gzip decoded *under* the cap.
* CDA's listing is served gzip-compressed (1.1 MB → ~100 KB). This exposed a real bug: the client
  sent `Accept-Encoding: gzip` manually, so Go's transport did **not** auto-decompress and the parser
  saw binary bytes. Fixed by decoding in `readResponse` — which also means the size cap applies to
  the decompressed body, i.e. a tiny gzip bomb cannot exhaust worker memory.

## Data quality observations

* CDA publishes **publication dates only**; the closing date exists solely inside the scanned PDF.
  The connector therefore leaves `closing_date` NULL with `closing_precision = 'unknown'` and the
  status resolves to `unknown`. This is deliberate: the QA gate is ≥99% deadline accuracy, so an
  empty deadline is acceptable where a guessed one is not.
* CDA titles are occasionally truncated at the source (`...02 no underground Water Tank`) — stored
  verbatim. Truncation repair is an editorial action, not a parser action.
* NUST rows are **deadline extensions**, so the connector sets `NoticeTypeRaw = "date extension"`,
  which classifies as `extension`. Both timestamps survive: 14:30 PKT receiving, 15:00 PKT opening.
* Neither portal requires a session, sets cookies we need, or blocks our user agent.

## Reproduce

```bash
cd backend
TR_LIVE_TESTS=1 go test ./internal/connectors/ -run TestLive -v
```
