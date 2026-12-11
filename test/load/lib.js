// Shared by the k6 scenarios: one transactional send against the REST API.
//
// Settings come from the environment, with the compose stack's defaults
// (make load-smoke, make load):
//   CONCORD_E2E_API_URL  base URL of concord-api
//   CONCORD_E2E_KEY      a live API key
//   CONCORD_E2E_DOMAIN   an active sending domain of that key's organization
import http from 'k6/http';
import { check } from 'k6';
import { Counter, Gauge } from 'k6/metrics';
import { readRpcCounts, withinBudgetRatio } from './metrics.js';

export const api = __ENV.CONCORD_E2E_API_URL || 'http://127.0.0.1:8080';
export const key = __ENV.CONCORD_E2E_KEY;
export const domain = __ENV.CONCORD_E2E_DOMAIN || 'example.test';

// accepted counts sends the API queued; limited counts sends a quota or rate
// limit refused (429 with a reason). Both are correct answers: the platform
// refusing volume past an organization's quota is the anti-spam design.
export const accepted = new Counter('concord_sends_accepted');
export const limited = new Counter('concord_sends_limited');

// SLO thresholds (deploy/observability/slos/concord-api.yaml): 99% of sends
// answered within 500 ms, 99.95% not answered 5xx. A 503 UNAVAILABLE with
// Retry-After is the documented fail-closed answer (docs/API.md errors): it is
// a well-formed answer for `checks` but counts against the 5xx budget in
// http_req_failed, so the run fails only when the SLO does. Any other answer
// (a 500, a 503 without its reason, a malformed body) fails `checks`.
export const thresholds = {
  'http_req_duration{name:send}': ['p(99)<500'],
  'http_req_failed{name:send}': ['rate<0.0005'],
  checks: ['rate==1'],
};

export function requireKey() {
  if (!key) {
    throw new Error('CONCORD_E2E_KEY is not set: run make load-smoke or make load');
  }
}

// send posts one message with a unique idempotency key and checks the answer.
export function send(tag) {
  const id = `${tag}-${Date.now()}-${__VU}-${__ITER}`;
  const res = http.post(
    `${api}/v1/send/transactional`,
    JSON.stringify({
      from: `load@${domain}`,
      to: ['load@example.org'],
      subject: `k6 ${tag} ${id}`,
      text: 'k6 load test',
    }),
    {
      headers: {
        Authorization: `Bearer ${key}`,
        'Content-Type': 'application/json',
        'Idempotency-Key': id,
      },
      tags: { name: 'send' },
      // A 429 is an expected answer, not a failed request.
      responseCallback: http.expectedStatuses(202, 429),
    },
  );
  if (res.status === 202) {
    accepted.add(1);
  } else if (res.status === 429) {
    limited.add(1);
  }
  check(res, {
    'answered 202 queued, 429 with a reason, or 503 failing closed': (r) =>
      (r.status === 202 && String(r.body).includes('"queued"')) ||
      (r.status === 429 && /"reason"\s*:\s*"(QUOTA_EXCEEDED|RATE_LIMITED)"/.test(String(r.body))) ||
      isFailClosed(r),
  });
  return res;
}

// isFailClosed reports a 503 UNAVAILABLE with Retry-After: a dependency (the
// rate limiter's Valkey, the scanner) refused to let the send through
// unchecked, which is the anti-spam design, not a broken answer.
function isFailClosed(r) {
  return (
    r.status === 503 &&
    Boolean(r.headers['Retry-After']) &&
    /"reason"\s*:\s*"UNAVAILABLE"/.test(String(r.body))
  );
}

// Core-side SLO: 99% of SendMessage RPCs answered within 35 ms
// (deploy/observability/slos/concord-core.yaml, send-message-latency). The
// core's own histogram is the source of truth, not the HTTP latency the API
// adds, so teardown reads the core's /metrics once and reports the share of
// SendMessage calls in the 35 ms bucket. The histogram is cumulative since the
// core started, so run it against a fresh stack (the nightly job does).
//   CONCORD_E2E_CORE_METRICS_URL  the core's admin /metrics endpoint
export const coreMetricsUrl =
  __ENV.CONCORD_E2E_CORE_METRICS_URL || 'http://127.0.0.1:9090/metrics';
export const coreSendWithinBudget = new Gauge('concord_core_send_message_within_35ms_ratio');

export const coreSendThresholds = {
  concord_core_send_message_within_35ms_ratio: ['value>=0.99'],
};

const sendMessageMethod = 'concord.core.v1.MessageService/SendMessage';
const authenticateMethod = 'concord.core.v1.CredentialService/Authenticate';

// The budgets are histogram boundaries of the core (views.go), spelled as the
// exposition prints them.
const sendBudgetLe = '0.035';
const authenticateBudgetLe = '0.002';

// readCoreMetrics fetches the core's /metrics text, failing the run when it
// cannot be read: a threshold on a gauge that was never set would pass
// silently. It returns null then.
function readCoreMetrics() {
  const res = http.get(coreMetricsUrl, { tags: { name: 'core_metrics' } });
  check(res, { 'core /metrics readable': (r) => r.status === 200 });
  return res.status === 200 ? String(res.body) : null;
}

// reportWithinBudget sets the gauge to the share of the RPC's calls within
// its budget between the readings. No samples (a renamed metric or label,
// another exporter format) fail too: the gauge would stay unset and its
// threshold pass.
function reportWithinBudget(gauge, rpcMethod, budgetLe, before, metricsText) {
  const ratio = withinBudgetRatio(readRpcCounts(metricsText, rpcMethod, budgetLe), before);
  check(ratio, { [`core /metrics has ${rpcMethod} samples`]: (r) => r !== null });
  if (ratio !== null) {
    gauge.add(ratio);
  }
}

// readCoreSendRatio returns the share of SendMessage calls within 35 ms since
// the core started, or null when it served none (nothing to judge).
export function readCoreSendRatio(metricsText) {
  return withinBudgetRatio(readRpcCounts(metricsText, sendMessageMethod, sendBudgetLe));
}

export function reportCoreSendRatio() {
  const metricsText = readCoreMetrics();
  if (metricsText !== null) {
    reportWithinBudget(coreSendWithinBudget, sendMessageMethod, sendBudgetLe, undefined, metricsText);
  }
}

// Core-side Authenticate SLO (PLAN.md Phase 1 exit): 99% of Authenticate RPCs
// within 2 ms, from the core's own histogram, for the same reason as the send
// check: a client in front of a 2 ms budget adds more noise than the budget.
// Unlike the send check it counts only the run: setup reads the counts after
// the warm-up call and teardown reads them again, so the cache-miss warm-up
// and earlier traffic are excluded and a stack need not be fresh.
export const coreAuthenticateWithinBudget = new Gauge('concord_core_authenticate_within_2ms_ratio');

export const coreAuthenticateThresholds = {
  concord_core_authenticate_within_2ms_ratio: ['value>=0.99'],
};

// readCoreAuthenticateCounts is the setup half. It returns the counts to pass
// to reportCoreAuthenticateRatio, or null when /metrics cannot be read (the
// check then fails and teardown has nothing to compare).
export function readCoreAuthenticateCounts() {
  const metricsText = readCoreMetrics();
  return metricsText === null ? null : readRpcCounts(metricsText, authenticateMethod, authenticateBudgetLe);
}

export function reportCoreAuthenticateRatio(countsBeforeRun) {
  const metricsText = readCoreMetrics();
  if (metricsText === null || countsBeforeRun === null) {
    return;
  }
  reportWithinBudget(coreAuthenticateWithinBudget, authenticateMethod, authenticateBudgetLe, countsBeforeRun, metricsText);
}
