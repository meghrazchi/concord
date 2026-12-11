// Authenticate: the credential authentication latency of the Mail Core
// (PLAN.md Phase 1 exit: p99 < 2 ms with a warm cache; make load-authenticate;
// nightly.yml).
//
// The scenario calls the core's CredentialService.Authenticate RPC directly,
// the cheapest real path that isolates it: every adapter makes this exact call
// per request, and concord-core publishes its RPC port on the compose stack.
// ConnectRPC accepts a plain JSON POST, and the credential travels in the
// authorization header, as adapters send it. The request does no other work
// than the cache lookup (a cache miss runs Argon2id, so setup warms the entry
// first; the cache TTL is 30 s and every iteration refreshes it by hitting it).
//
// What is measured: http_req_waiting, the time from the request being sent to
// the first response byte. It excludes connection setup (k6 keeps the
// connection alive) and body download, but it still includes the Docker
// loopback proxy and k6's own scheduling, so a pass here is stricter than the
// core-side time and a failure on a loaded CI runner is not proof the core is
// slow: rerun on a quiet machine before chasing it. There is no 2 ms boundary
// in the core's histograms (the smallest is 5 ms), so no core-side SLO query
// exists for Authenticate.
//
// Checks assert a well-formed answer; thresholds own the budgets (the same
// split as the send scenarios in lib.js).
//   CONCORD_E2E_CORE_URL   base URL of the core's RPC port
//   CONCORD_E2E_KEY        a live API key
//   LOAD_AUTH_RATE         requests per second (default 200)
//   LOAD_AUTH_DURATION     run time (default 1m)
import http from 'k6/http';
import { check } from 'k6';
import { requireKey, key } from './lib.js';

const coreUrl = __ENV.CONCORD_E2E_CORE_URL || 'http://127.0.0.1:8082';
const rate = Number(__ENV.LOAD_AUTH_RATE || 200);
const duration = __ENV.LOAD_AUTH_DURATION || '1m';
const authenticateUrl = `${coreUrl}/concord.core.v1.CredentialService/Authenticate`;

export const options = {
  scenarios: {
    authenticate: {
      executor: 'constant-arrival-rate',
      rate,
      timeUnit: '1s',
      duration,
      preAllocatedVUs: 10,
      maxVUs: 50,
    },
  },
  thresholds: {
    'http_req_waiting{name:authenticate}': ['p(99)<2'],
    'http_req_failed{name:authenticate}': ['rate<0.0005'],
    checks: ['rate==1'],
  },
};

function authenticate(tag) {
  const res = http.post(authenticateUrl, '{}', {
    headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
    tags: { name: tag },
  });
  check(res, {
    'answered 200 with the principal': (r) => r.status === 200 && String(r.body).includes('"principal"'),
  });
  return res;
}

// Setup fills the core's credential cache so the run measures the cached path.
export function setup() {
  requireKey();
  authenticate('authenticate_warmup');
}

export default function () {
  authenticate('authenticate');
}
