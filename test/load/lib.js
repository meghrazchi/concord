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

// readCoreSendRatio returns the share of SendMessage calls within 35 ms, or
// null when the core served none (nothing to judge).
export function readCoreSendRatio(metricsText) {
  let total = 0;
  let within = 0;
  for (const line of metricsText.split('\n')) {
    if (!line.startsWith('rpc_server_call_duration_seconds_') || !line.includes(sendMessageMethod)) {
      continue;
    }
    const value = Number(line.slice(line.lastIndexOf(' ') + 1));
    if (line.startsWith('rpc_server_call_duration_seconds_count{')) {
      total += value;
    } else if (line.startsWith('rpc_server_call_duration_seconds_bucket{') && /le="0\.035"/.test(line)) {
      within += value;
    }
  }
  return total > 0 ? within / total : null;
}

// reportCoreSendRatio fails the run when the metrics cannot be read: a
// threshold on a gauge that was never set would pass silently.
export function reportCoreSendRatio() {
  const res = http.get(coreMetricsUrl, { tags: { name: 'core_metrics' } });
  check(res, { 'core /metrics readable': (r) => r.status === 200 });
  if (res.status !== 200) {
    return;
  }
  const ratio = readCoreSendRatio(String(res.body));
  // No SendMessage series (a renamed metric or label, another exporter
  // format) must fail too: the gauge would stay unset and its threshold pass.
  check(ratio, { 'core /metrics has SendMessage samples': (r) => r !== null });
  if (ratio !== null) {
    coreSendWithinBudget.add(ratio);
  }
}
