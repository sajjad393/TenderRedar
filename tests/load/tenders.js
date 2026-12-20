// k6 load test for GET /api/v1/tenders — spec §10: 50 rps, p95 < 300 ms.
//
//   k6 run tests/load/tenders.js
//   BASE=https://tenderradar.pk INTERNAL_TOKEN=… k6 run tests/load/tenders.js
//
// Two things about this script are deliberate:
//
// * It uses a **constant-arrival-rate** executor, not a fixed number of virtual
//   users. A closed loop of N VUs lowers the request rate as the server slows
//   down, which hides exactly the degradation the test exists to find.
// * It sends `X-Internal-Token`, the same header the Next.js server uses. The
//   public tier is rate limited to 120 requests/minute per address by design
//   (spec §6.4), so a legitimately unauthenticated 50 rps run is a test of the
//   rate limiter, not of the API. Measure the API with the header; verify the
//   limiter with tests/load/ratelimit.js.
import http from 'k6/http'
import { check } from 'k6'

const BASE = __ENV.BASE || 'http://127.0.0.1:8080'
const TOKEN = __ENV.INTERNAL_TOKEN || ''

export const options = {
  scenarios: {
    catalogue: {
      executor: 'constant-arrival-rate',
      rate: 50,
      timeUnit: '1s',
      duration: '30s',
      preAllocatedVUs: 50,
      maxVUs: 200,
    },
  },
  thresholds: {
    // The number from the spec, and a much tighter one for errors: a fast
    // response that is a 500 is not a passing test.
    http_req_duration: ['p(95)<300'],
    http_req_failed: ['rate<0.01'],
    checks: ['rate>0.99'],
  },
}

export default function () {
  const headers = TOKEN ? { 'X-Internal-Token': TOKEN } : {}
  // A different query per iteration: this is the reader who filters, not one
  // cached URL being served over and over.
  const params = new URLSearchParams({ limit: '20' })
  if (__ITER % 2 === 1) params.set('sort', 'closing_soon')
  if (__ITER % 3 === 0) params.set('hq_city', 'Islamabad')

  const res = http.get(`${BASE}/api/v1/tenders?${params.toString()}`, { headers })

  check(res, {
    'is 200': (r) => r.status === 200,
    'has items array': (r) => {
      try {
        return Array.isArray(r.json('items'))
      } catch (e) {
        return false
      }
    },
    'carries an ETag': (r) => Boolean(r.headers['Etag'] || r.headers['ETag']),
  })
}
