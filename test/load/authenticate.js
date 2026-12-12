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
// Two measurements, one owner each:
//  - The 2 ms budget is owned by the core's own histogram
//    (rpc_server_call_duration_seconds, boundary 0.002): setup reads the
//    Authenticate counts after the warm-up, teardown reads them again, and the
//    threshold concord_core_authenticate_within_2ms_ratio >= 0.99 is p99 <= 2
//    ms over the run's requests (a run with no samples fails). The client
//    cannot own it: http_req_waiting includes the Docker loopback proxy and
//    k6 scheduling, which on a GitHub runner put p99 at 5 ms and the maximum
//    at 200 ms against a 0.23 ms median.
//  - http_req_waiting (request sent to first response byte, no connection
//    setup or body download) stays as a loose sanity bound, p(99)<20, that
//    catches a broken cache (every call running Argon2id) and not runner
//    noise.
//
// Checks assert a well-formed answer; thresholds own the budgets (the same
// split as the send scenarios in lib.js).
//   CONCORD_E2E_CORE_URL   base URL of the core's RPC port
//   CONCORD_E2E_KEY        a live API key
//   CONCORD_E2E_CORE_METRICS_URL  the core's admin /metrics endpoint
//   LOAD_AUTH_RATE         requests per second (default 200)
//   LOAD_AUTH_DURATION     run time (default 1m)
import http from 'k6/http';
import { check } from 'k6';
import {
  requireKey,
  key,
  coreAuthenticateThresholds,
  readCoreAuthenticateCounts,
  reportCoreAuthenticateRatio,
} from './lib.js';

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
    ...coreAuthenticateThresholds,
    'http_req_waiting{name:authenticate}': ['p(99)<20'],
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

// Setup fills the core's credential cache so the run measures the cached path,
// then records the core's Authenticate counts so teardown judges only the run.
export function setup() {
  requireKey();
  authenticate('authenticate_warmup');
  return { countsBeforeRun: readCoreAuthenticateCounts() };
}

export default function () {
  authenticate('authenticate');
}

export function teardown(data) {
  reportCoreAuthenticateRatio(data.countsBeforeRun);
}
