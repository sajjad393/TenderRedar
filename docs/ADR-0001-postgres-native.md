# ADR-0001 — Use plain PostgreSQL instead of Supabase

**Status:** Accepted · **Date:** 2026-12-19 · **Supersedes:** the implicit "Postgres via Supabase" assumption in the V1 spec

---

## 1. Context

The original plan leaned on Supabase for four things at once:

| Need | Supabase component | Where the spec depended on it |
|---|---|---|
| Database | Supabase Postgres (+ `pgcrypto`, `pg_trgm`) | §3 schema |
| **Auth** | Supabase Auth (GoTrue) | `users.role`, RBAC in `internal/auth`, §7 admin endpoints |
| **File storage** | Supabase Storage | §6 `storage_key`, `raw/...` + `docs/...` keys |
| Auto-generated REST/RPC | PostgREST | implicitly, for admin screens |

The decision: **run PostgreSQL ourselves** — a normal `postgres:16` instance we control — and build the three companion pieces (auth, storage, API) in Go, which the spec already specifies anyway.

This is a good call for this product specifically. TenderRadar's data model is the moat: trigram dedup, `tsvector` FTS with weighted fields, append-only version/change history, partial indexes on enum states, `pg_trgm` against government-portal name chaos. That is 100% stock PostgreSQL. Supabase adds a control plane, a dashboard and an auth service on top of a database we'd be tuning by hand regardless — while adding a second set of credentials, a vendor whose Postgres version you don't pick, and a connection pooler (Supavisor) between you and `pgxpool`. The Go API was already going to own every query.

**Nothing in the spec needs to change conceptually.** What changes is the *ops* half: auth, storage, migrations, backups, connection management, monitoring. Those were the gaps in the original document — going Postgres-native forces them to be specified instead of deferred.

---

## 2. Decision

1. **PostgreSQL 16** (self-hosted, containerised) is the only database. No Supabase project.
2. **Auth** is built in Go: argon2id + short-lived JWT + rotating refresh tokens, all inside our own `users`/`refresh_tokens` tables.
3. **Object storage** is the local filesystem, content-addressed under `STORAGE_ROOT` — no MinIO, no S3, no buckets. See **ADR-0002**.
4. **Schema changes** go through numbered SQL files + a checksum-guarded runner (`scripts/migrate.sh`), not a dashboard.
5. **Admin UI** reads/writes through the Go API — same contract as the public site — so there is exactly one authorisation path.

---

## 3. Replacement matrix (what we lose, what replaces it)

| Supabase gave us | Replaced by | Effort | Notes |
|---|---|---|---|
| Managed Postgres 15/16 | `postgres:16-alpine` + `infra/postgres/postgresql.prod.conf` | none | We pick the version, the extensions, the tuning |
| Connection pooler (Supavisor) | `pgxpool` in-process + role-level `pool_max_conns` | none | Add PgBouncer only above ~200 concurrent clients |
| Auth (signup, login, JWT, refresh, OAuth, magic links) | **Built here** — `0002_auth.sql` + `internal/auth` | **~3–5 dev days** | The real cost of this decision. See §4 |
| Row-Level Security auto-wired to `auth.uid()` | Application-level authorization in Go | none | We never used RLS: one API, server-side filters, `tender_sources.legal_review_status` gate |
| Storage buckets + signed URLs | local filesystem + HMAC-signed `/files/` URLs (**ADR-0002**) | ~0.5 day | Same key scheme as spec §6 |
| PostgREST auto-API | Go handlers (already specified in §7) | none | Removes a second, unguarded data path |
| Studio / table editor | `psql`, plus Metabase or pgAdmin on a private port | none | Migrations must not live in a GUI |
| Realtime subscriptions | Not needed for V1 (302/ISR revalidate) | none | If the admin queue needs live updates, use SSE or `LISTEN/NOTIFY` |
| Edge Functions | Go worker (already specified) | none | Long pollers can't run serverless anyway |
| Backups (daily, 7-day) | `scripts/backup.sh` + `pgbackups` volume + off-site R2 | ~1 day | Better: you choose retention and can add PITR |
| Logs/metrics | `pg_stat_statements` + `postgres_exporter` → Prometheus/Grafana (or Netdata on one box) | ~1 day | |

**Net:** roughly **5–7 extra engineering days** vs Supabase, in exchange for owning the schema, the tuning, the auth semantics and the cost curve.

---

## 4. Auth design (the one thing Supabase really was doing)

```
POST /api/v1/auth/register  → argon2id hash → users row → verification email
POST /api/v1/auth/login     → verify → access JWT (15 min) + refresh token (30 d)
POST /api/v1/auth/refresh   → validate hash, rotate: revoke old, issue new pair
POST /api/v1/auth/logout    → revoke refresh token
POST /api/v1/auth/reset-request / reset-confirm
GET  /api/v1/auth/me
```

- **Hashing:** argon2id, `m=64 MiB, t=3, p=2` (encoded string in `users.password_hash`, tunable via env). Verify with constant-time compare. Never SHA/MD5, never reversible.
- **Access token:** HS256 JWT, 15 min, claims `sub`, `role`, `iss`, `exp`, `jti`. Store nothing server-side. If you ever add multiple API instances across regions, switch to RS256/EdDSA so they don't share a secret.
- **Refresh token:** 32 random bytes (not a JWT), returned to the client as `HttpOnly; Secure; SameSite=Lax` cookie **and** as a body token for mobile. Only its SHA-256 lives in `refresh_tokens.token_hash`. Rotation on every use; `replaced_by` gives you token-reuse detection — if a revoked token is presented, revoke the whole chain (that's an active-theft signal).
- **Roles:** `user` / `reviewer` / `admin`, exactly as the spec's enum. Middleware checks role before the admin routes in §7; the DB never trusts a client-supplied role.
- **Throttling:** Redis counter per `email+ip` (5 failures / 15 min → exponential backoff), durable trail in `auth_attempts`.
- **Sessions list:** "sign out everywhere" = `UPDATE refresh_tokens SET revoked_at = NOW() WHERE user_id = $1`.
- **What we deliberately skip in V1:** OAuth social login, magic links, MFA, SAML. All are additive later — OAuth is ~1 day per provider once the token model above exists.

Security rules that are easy to get wrong without a BaaS doing them for you:
- `JWT_SECRET` ≥ 32 bytes from `openssl rand -base64 48`; rotate with a `kid`-based key set, not by breaking every session.
- Password reset tokens: single-use, 30–60 min TTL, invalidate on password change, and always return the same response whether or not the email exists.
- Never log tokens, `Authorization` headers, or `password_hash`.

---

## 5. Connection management

| Client | Role | Pool |
|---|---|---|
| Go API (`pgxpool`) | `tenderradar_app` | `pool_max_conns=20`, `max_conn_lifetime=30m` |
| Go worker | `tenderradar_app` | `pool_max_conns=10` |
| Migrations (`psql`) | `tenderradar` (owner) | 1, short-lived |
| Backup job (`pg_dump`) | `tenderradar` | 1, short-lived |
| BI / exports | `tenderradar_readonly` | 2 |

`max_connections=120` with headroom for superuser + psql. **Add PgBouncer (transaction pooling) only when** the API runs >3 replicas or total clients approach ~200; then point `pool_max_conns` down and put PgBouncer in front in `transaction` mode. Note: transaction pooling breaks `LISTEN/NOTIFY` and session-level `SET`, so audit for those first.

The role split is a real safeguard, not ceremony: `tenderradar_app` **cannot** run DDL. A SQL-injection or a bad migration shipped from the API code path fails loudly instead of silently reshaping the schema.

---

## 6. Migrations

`scripts/migrate.sh` — forward-only, no dependency:

- applies `backend/migrations/NNNN_*.sql` in lexical order inside a transaction each;
- records `name` + `sha256` in `schema_migrations`;
- **refuses to run if an applied file changed** (drift guard — stops the classic "prod and repo disagree" failure);
- `--status` prints what's applied.

Rules: one concern per file; never edit an applied migration (add `0005_fix_*.sql`); idempotent seeds live in `migrations/seed/` and are run explicitly via `make seed`, not automatically. `0001_init.sql` includes a guarded `GRANT` block so the app role picks up privileges even when the roles are created before the schema.

If the team later wants rollbacks/versioning UI, adopt **goose** (closest to this format) — the files stay valid SQL.

---

## 7. Backups & recovery (this is where self-hosting is won or lost)

| Layer | Tool | RPO / RTO | Frequency |
|---|---|---|---|
| Logical dump | `scripts/backup.sh` (custom format, checksummed, off-site to R2) | 24 h / ~15 min | nightly 02:15 UTC, 14 daily + 8 weekly retained |
| Physical + PITR | **pgBackRest** or WAL-G → R2, `archive_mode=on` | ~5 min / ~10 min | continuous WAL |
| Restore drills | `make restore-drill` → `tenderradar_restore` | — | **monthly, non-negotiable** |

The dump script refuses to write a "successful" backup under 10 KB and verifies it with `pg_restore --list` — an empty dump that silently reports OK is the most common self-hosted outage. For V1 beta the nightly dump is sufficient; turn on WAL archiving before you take paying customers, because losing 24 h of `tender_changes` history is losing the product's differentiator.

Object storage: documents live on local disk and are archived by the same nightly job (`storage-<ts>.tar.gz`) — but a copy on the same disk is not a backup, so sync `data/backups` off-host. Details and accepted risks: **ADR-0002 §5**.

---

## 8. What actually changes in the original spec

| Spec section | Change |
|---|---|
| §2.1 / §2.2 repo layout | Add `scripts/` (migrate, backup, restore), `infra/` (compose, Caddy, postgres conf); add `internal/auth` real endpoints; `documents` uses aws-sdk-go-v2 presigner |
| §3 schema | `0001_init.sql` is now runnable as written, plus: `set_updated_at()` triggers, `normalize_reference()` + trigger, `public_code` default from the sequence, self-parent CHECKs, FKs on `admin_reviews.assigned_to/resolved_by`, GIN/partial indexes for the OCR + scan queues, `UNIQUE (source_id, external_id, sha256)` on raw snapshots |
| §3 "fts" | **FTS fixed:** titles/refs/offices/locations use `simple` + `unaccent` (the `english` config mangles Urdu and proper nouns); prose keeps `english` stemming. Search on Urdu titles now works |
| §6 documents | `S3_ENDPOINT`-agnostic; presigned GETs instead of public buckets; ClamAV before `scan_status = 'clean'` (as specified) |
| §7 API | Adds the missing `/auth/*` routes + `/admin/reviews` assignment; public API gets per-IP rate limiting |
| §8 frontend | Unchanged. If Next.js is on Vercel, only `NEXT_PUBLIC_API_URL` points at the Caddy origin; SSR uses `API_INTERNAL_URL` |
| §9 compose | Replaced by working `docker-compose.yml` (dev) and `docker-compose.prod.yml` (single host, TLS, backups, no exposed DB port) |
| §10 sprint plan | **Sprint 1 gains** role split + migration runner + backup/restore drill; **Sprint 2 gains** `internal/auth` (signup/login/refresh/reset) — budget 3–5 days, it's the main new work |

Points I deliberately did **not** carry over from the spec's assumptions: no RLS (single trusted API), no PostgREST-style auto endpoints, no dashboard-based schema changes.

---

## 9. Deployment topologies

**A. Single VPS (recommended for V1) — 4 vCPU / 8 GB, ~$24–40/mo**
`docker-compose.prod.yml`: Postgres + Redis + API + worker + OCR + Next.js + Caddy. Postgres publishes no host port. R2 for objects and off-site dumps.

**B. Managed Postgres + container host**
Neon / Supabase-the-database-only / RDS / Railway for Postgres; Fly.io / Render / Hetzner for the Go API + worker; Vercel for Next.js. `DATABASE_URL` changes; everything else in this repo is unchanged. Choose this if nobody on the team wants to own `pg_upgrade` and WAL archiving. Cost is 1.5–2.5× option A, ops burden near zero.

**C. Hybrid (likely what you'll land on)**
Self-hosted Postgres on a VPS (or option B's managed Postgres), Next.js on **Vercel**, workers on the same VPS. Nothing in this design blocks that — the Go API is the only thing Vercel cannot run (long pollers, browser automation, ClamAV, OCR), and it already lives outside the Next.js deployment.

Whichever you pick: run **two** Postgres instances in staging, not a `staging` schema on prod — the parser-replay and idempotency tests need a database they can truncate freely.

---

## 10. Cost & lock-in comparison

| | Supabase Pro | Option A (VPS) | Option B (managed PG + Fly + Vercel) |
|---|---|---|---|
| Monthly | ~$25 + compute add-ons | ~$24–40 all-in | ~$45–90 |
| Postgres version | vendor-chosen | you choose | vendor-chosen |
| PITR | paid add-on | pgBackRest, free | paid tier |
| Egress for PDFs/S3 | separate | R2 free egress | R2 |
| Auth included | ✅ | built (5–7 days once) | built (same) |
| Lock-in | medium (auth users, storage keys) | none | low |

The honest trade: Supabase is cheaper *this month*; option A is cheaper from month 3 and gives you the extension/tuning control this search-heavy schema wants. Option B buys the ops burden back for ~$30/month.

---

## 11. Security checklist (self-hosted specifics)

- [ ] Postgres not reachable from the internet; `pg_hba` allows `scram-sha-256` on the compose network only, `peer` for local admin.
- [ ] Separate `app` / `owner` / `readonly` roles; app role has no `CREATEDB`, no `SUPERUSER`, no DDL.
- [ ] `REVOKE ALL ON SCHEMA public FROM PUBLIC` (in `01_roles.sh`).
- [ ] Secrets in `.env` (chmod 600) or Docker secrets / SOPS — never in the image, never in git.
- [ ] TLS terminates at Caddy; HSTS, `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` (see `infra/Caddyfile`).
- [ ] Nightly dump **verified by restore drill**, encrypted at rest in R2.
- [ ] `pg_stat_statements` on; slow-query log at 300 ms; alert on `consecutive_failures >= 5` per source.
- [ ] Dependency + base-image scanning on the Go and Next.js images; `postgres:16-alpine` pinned by digest (not `latest`).
- [ ] No `logging` of PII, tokens, or full `raw_payload` blobs (they can contain contact details).

---

## 12. Consequences

**Positive**
- One credential model, one API authorisation path, one place to reason about access.
- Full control of the extensions and planner settings this search/dedup workload depends on.
- Free PITR and egress via R2; cost curve flattens as data grows (raw snapshots will dominate storage).
- No `auth.uid()`-style coupling in schema or queries.

**Negative / accepted risks**
- **We own auth.** 3–5 extra dev days, plus the ongoing obligation to get token rotation and reset flows right. Mitigation: keep `/auth/*` small, boring, and covered by table-driven tests.
- **We own backups and upgrades.** Mitigation: automated dump + monthly restore drill now; PITR before paying customers; `pg_upgrade` planned annually against a staging copy.
- **No instant admin table editor.** Mitigation: `make psql`, `tenderradar_readonly` for Metabase, and every schema change through migrations.
- Managed failover is ours to build if it's ever needed (single-node V1 is an accepted SPOF — documented, not accidental).

---

## 13. Open decisions for you

1. **Topology:** A (single VPS), B (managed Postgres + separate hosts) or C (hybrid with Vercel for `web`)?
2. **PITR from day one or after beta?** My recommendation: nightly dumps for beta, pgBackRest to R2 before the first paying customer.
3. **Where does `web` live** — Vercel (zero ops, per-request SSR cost) or the same VPS behind Caddy (one origin, no CORS)?
4. **Notification channel for V1:** email only, or drop digests from V1 entirely and ship "saved tenders" first? The `notification_deliveries` table is in place either way.

---

## 14. Files produced with this decision

```
tenderradar/
├── docker-compose.yml               # dev: PG16 + Redis + api + worker + ocr + web (local FS storage)
├── docker-compose.prod.yml          # single host: no exposed DB port, local storage volume, backups, Caddy TLS
├── Makefile                         # up / migrate / seed / psql / backup / restore-drill
├── .env.example                     # DB roles, auth, S3, SMTP, scraping politeness
├── infra/
│   ├── Caddyfile                    # TLS + /api -> Go, /files -> signed doc stream, / -> Next.js
│   └── postgres/
│       ├── postgresql.prod.conf     # tuned for 4 vCPU / 8 GB
│       └── 01_roles.sh              # least-privilege app/readonly roles
├── scripts/
│   ├── migrate.sh                   # forward-only + checksum drift guard
│   ├── backup.sh                    # pg_dump → verify → off-site → prune
│   └── restore.sh                   # safe restore + smoke test
├── backend/migrations/
│   ├── 0001_init.sql                # spec §3, corrected & runnable
│   ├── 0002_auth.sql                # auth, notifications, views, scheduler helper
│   └── seed/0001_orgs_sources.sql   # 12 sources (all disabled pending legal) + 8 orgs + aliases
├── backend/internal/storage/
│   ├── local.go                     # content-addressed local store + signed URLs
│   └── local_test.go                # dedup, atomicity, traversal, signatures (go test)
└── docs/ADR-0002-local-filesystem-storage.md
```
