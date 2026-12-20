# Load results

Target from the spec (§10): **50 requests/second on `/api/v1/tenders`, p95 under 300 ms.**

Measured with `backend/cmd/loadtest` (open loop, fixed arrival rate) against the
local stack — one API process, PostgreSQL on a Unix socket, Redis, Next.js on a
separate port, all on one shared machine. The canonical k6 script for CI is
`tests/load/tenders.js`; these are the same measurement run here.

```
go run ./cmd/loadtest -url http://127.0.0.1:8080/api/v1/tenders \
    -rps 50 -duration 30s -header "X-Internal-Token: $INTERNAL_TOKEN"
```

| Run | Requests | Achieved | p50 | p95 | p99 | Errors |
|---|---|---|---|---|---|---|
| One repeated URL (what the Next server usually asks for) | 999 | 50.0 rps | 1 ms | **1 ms** | 2 ms | 0 |
| Every request a unique query (`-jitter`) | 999 | 50.0 rps | 1 ms | **2 ms** | 2 ms | 0 |

Both are far inside the 300 ms budget. Two honest caveats:

1. **The dataset is small.** Nine published tenders means the planner never has to
   work. On a production catalogue of tens of thousands the query cost, not the
   HTTP path, will dominate; the number to watch is the `-jitter` one, because it
   cannot be served from a warm repeated URL.
2. **The internal-token path is used deliberately.** The public tier is capped at
   120 requests/minute per address (spec §6.4), so an unauthenticated 50 rps run
   measures the limiter, not the API: it returns 429 for 100% of requests.
   `tests/load/ratelimit.js` asserts exactly that.

Single-host, single-process figures; they say "the API is not the bottleneck at
V1 scale", not "this scales to 5,000 rps".
