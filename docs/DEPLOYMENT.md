# Deploying TenderRadar

Two hosts, because the two halves have nothing in common:

```
                       ┌──────────────────────────────────────────┐
  browser  ──HTTPS──▶  │  Vercel: web/  (Next.js 15)              │
                       │  · renders every page                    │
                       │  · proxies /api/* to the Go API          │
                       │  · never exposes the API to browsers     │
                       └───────────────┬──────────────────────────┘
                                       │ HTTPS + X-Internal-Token
                                       ▼
                       ┌──────────────────────────────────────────┐
                       │  Fly.io (or any Docker host): backend/   │
                       │   api     → :8080  chi router            │
                       │   worker  → scheduler loop, no port      │
                       │   volume  → /data/storage (SQLite-free)  │
                       └───────┬───────────────────────┬──────────┘
                               │                       │
                     Postgres (Supabase /       Redis (Upstash):
                     Neon / Render / Fly)       rate limits + locks
```

Why not everything on Vercel: `cmd/api` is a long-running server with a `pgxpool`
and Redis-backed rate limiting, and `cmd/worker` is a 30-second loop that runs the
scheduler, extraction passes, document/OCR processing and digest delivery. Neither
is a function. Vercel Hobby also caps cron at once a day, so "run the worker from
cron" would leave extraction dead between runs.

## Current state (2026-12-20)

| Piece | Where | Status |
|---|---|---|
| Web | Vercel project `tenderradar` (`prj_Mphm1KRCBvUCW2Ds1BUuKFOKdwCm`), root dir `web`, linked to `sajjad393/TenderRedar` | **Deployed, build ready.** Commit `c718271`, Node 26.x |
| Backend | `fly.toml` in this repo | **Not deployed** — needs a host account (see §2) |
| Database | — | **Not created.** The Supabase free plan is at its 2-project limit and the paused project cannot be restored through the connected account |
| Redis | — | **Not created** (Upstash free tier recommended) |

Two things gate the live site right now:

1. **Vercel Deployment Protection** is on for the team, so every URL answers
   "Protected by Vercel Authentication". Turn it off for this project in
   *Settings → Deployment Protection → Vercel Authentication → Disable*, or add a
   custom domain: the team default is `all_except_custom_domains`, so a domain
   added to the project is public immediately.
2. **`API_INTERNAL_URL` points at `https://tenderradar.fly.dev/api/v1`**, which
   does not exist yet. Pages still render (200, empty lists, degraded state)
   because every API call in a server component is wrapped in a timeout, but
   nothing has real data until the backend is up.

Vercel build notes learned the hard way: this environment only accepts
**Node 26.x** (20.x is reported as "invalid or discontinued"), and it refuses to
build a **vulnerable Next.js** — 15.5.4 is blocked with
`VULNERABLE_NEXTJS_VERSION`, so the repo pins 15.5.31.

## 0. Prerequisites

- `flyctl` (or Render/Railway equivalent), `psql` client, `openssl`.
- A Postgres database and a Redis database. Any of:
  - **Supabase** — free, but the plan allows **2 active projects**; a paused
    project still counts, so you may need to delete or upgrade one first.
    Use the *session* pooler on `:5432`, `sslmode=require`.
  - **Neon** — free tier, direct connection string works as-is.
  - **Render / Fly Postgres** — cheap, same network as the app.
  - **Upstash** for Redis: use the `rediss://` TLS URL.

## 1. Create the schema (from your laptop, not the container)

Migrations are forward-only, checksummed and must run as the database owner:

```bash
export DATABASE_OWNER_URL='postgres://USER:PASSWORD@HOST:5432/tenderradar?sslmode=require'
./scripts/migrate.sh            # 0001 … 0011, each in its own transaction
./scripts/migrate.sh --status   # what is applied, checksum-matched
```

Then load the reference data (organizations, sources):

```bash
for f in backend/migrations/seed/*.sql; do psql "$DATABASE_OWNER_URL" -v ON_ERROR_STOP=1 -f "$f"; done
```

Notes that cost time if you skip them:

- **Transaction pooler (Supabase `:6543`)** — prepared statements break. Use the
  session pooler on `:5432`, or append
  `&default_query_exec_mode=simple_protocol` to `DATABASE_URL`.
- `pg_stat_statements` is created only if the server preloads it; the migration
  raises a notice and continues when it cannot, so do not treat that as failure.
- Grants to the `tenderradar_app` / `tenderradar_readonly` roles are conditional
  (`IF EXISTS`). A single-role deployment (Supabase, Neon) is fine; a
  split-role deployment needs those roles created first, as
  `docker-compose.yml` does through `infra/postgres/01_roles.sh`.

## 2. Deploy the backend

```bash
fly launch --no-deploy --copy-config --name tenderradar --region sin
fly volumes create tr_storage --size 3 --region sin
cp .env.production.example .env.production      # fill it in
fly secrets import < .env.production
fly deploy
fly status                                      # api + worker both "started"
curl -s https://tenderradar.fly.dev/health      # {"status":"ok",...}
curl -s https://tenderradar.fly.dev/ready       # database reachable
```

`fly.toml` in the repo root already encodes: one image, two processes
(`api`, `worker`), an HTTP service only on `api`, a health check on `/health`,
and a volume mounted at `/data/storage` for both processes.

`/health` is liveness only — it stays 200 during a database blip, on purpose, so
the orchestrator does not restart a healthy process. `/ready` is the one that
checks Postgres.

Scaling rules:

- **worker = exactly one machine.** It takes Redis locks per source, so extra
  workers are safe but add nothing; extra machines only add chatter.
- **api can scale to N** machines; the rate limiter is in Redis, so limits are
  shared rather than per-container.
- Never enable `auto_stop_machines` on the worker's host — a stopped worker
  means no extraction, no digests, no document processing.

Render and Railway equivalents: create a Web Service from `backend/Dockerfile`
(command `/app/api`, health check `/health`) plus a Background Worker from the
same image (command `/app/worker`), and attach a persistent disk at
`/data/storage` to both.

## 3. Deploy the web app

Vercel project `tenderradar`, **root directory `web`**, framework Next.js.
Environment variables (Production + Preview):

| Key | Value |
|---|---|
| `API_INTERNAL_URL` | `https://<api-host>/api/v1` — the origin Vercel's server components call |
| `INTERNAL_API_TOKEN` | must equal the API's `INTERNAL_API_TOKEN` |

There is deliberately no `NEXT_PUBLIC_API_URL`: the browser never talks to the Go
API. Every data fetch happens in a server component or a route handler, so there
is no CORS to configure and the session cookie stays first-party.

`POSTGRES_URL`/`DATABASE_URL` are **not** needed by the web app — it has no
database access of its own.

Changing `API_INTERNAL_URL` requires a redeploy (server components read it at
runtime, but Vercel caches the deployment's env).

## 4. Verify the deployment end to end

```bash
# 1. the API is up and can see the database
curl -s https://<api-host>/health
curl -s https://<api-host>/ready

# 2. the web app renders a real page from the API
curl -s https://<web-host>/tenders | grep -c 'tender-row'

# 3. a real extraction pass (this is the part cron would have broken)
fly ssh console -a tenderradar -C "/app/worker -extract-only"

# 4. the browser path
BASE=https://<web-host> python3 web/e2e/smoke.py
```

Then log in as an operator, register a test site, run it once, and export CSV —
the three things an extraction platform is actually for.

## Documents and OCR

`ALLOW_UNSCANNED_DOCUMENTS` is refused outside `development`, so with no
`CLAMAV_ADDR` the worker still fetches and stores tender documents but marks them
`pending` and the API refuses to serve them. That is the intended failure: an
unscanned PDF must not reach a bidder.

To turn document serving on, run both sidecars in the same private network:

- `ocr-worker/` (this repo) on port 8090, `read_only`, tmpfs `/tmp` → set
  `OCR_SERVICE_URL=http://<ocr>:8090`
- a ClamAV container → set `CLAMAV_ADDR=<clamav>:3310`

On Fly: `fly machine run` the OCR image and `clamav/clamav:stable` in the same
6PN network, then keep their hostnames out of the public internet.

## Backups

`/data/storage` holds every export, document and raw snapshot; Postgres holds the
rest. Both need copying off-host:

```bash
./scripts/backup.sh           # pg_dump + tar of STORAGE_ROOT into BACKUP_DIR
# then rsync/rclone that directory somewhere that is not this machine
```

A backup you have never restored is a rumour: `./scripts/restore.sh` exists for
the drill, and the drill is the point.

## Costs at the time of writing

| Piece | Plan | Monthly |
|---|---|---|
| Vercel (web) | Hobby | 0 |
| Fly, 2 processes × shared-cpu-1x/1GB + 3 GB volume | pay-as-you-go | ~5-8 |
| Postgres | Supabase/Neon free, Render 30-day free | 0 |
| Redis | Upstash free tier | 0 |

The free Postgres tiers pause or expire; the worker will log connection failures
and the site will degrade, not corrupt, because every write is a transaction and
extraction jobs record their own failures.
