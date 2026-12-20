// Verifies the public rate limiter actually limits — the other half of the load
// story. Without this, "the API does 50 rps" is only true for callers holding the
// internal token.
//
//   k6 run tests/load/ratelimit.js
//
// Expect: the first requests succeed, then 429s with a Retry-After header, and
// the run as a whole fails if *nothing* was ever limited.
import http from 'k6/http'
import { check } from 'k6'
import { Counter } from 'k6/metrics'

const BASE = __ENV.BASE || 'http://127.0.0.1:8080'
const limited = new Counter('rate_limited')

export const options = {
  scenarios: {
    burst: {
      // Far above the 120/minute public budget, from one address, on purpose.
      executor: 'constant-arrival-rate',
      rate: 20,
      timeUnit: '1s',
      duration: '20s',
      preAllocatedVUs: 20,
      maxVUs: 60,
    },
  },
  thresholds: {
    // The only assertion that matters here: the limiter must bite.
    rate_limited: ['count>0'],
  },
}

export default function () {
  const res = http.get(`${BASE}/api/v1/tenders?limit=5`, { tags: { name: 'public-tenders' } })
  if (res.status === 429) {
    limited.add(1)
    check(res, {
      'says Retry-After': (r) => Boolean(r.headers['Retry-After']),
    })
    return
  }
  check(res, { 'is 200 before the limit': (r) => r.status === 200 })
}
