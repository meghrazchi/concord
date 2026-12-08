// Shared by the k6 scenarios: one transactional send against the REST API.
//
// Settings come from the environment, with the compose stack's defaults
// (make load-smoke, make load):
//   CONCORD_E2E_API_URL  base URL of concord-api
//   CONCORD_E2E_KEY      a live API key
//   CONCORD_E2E_DOMAIN   an active sending domain of that key's organization
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

export const api = __ENV.CONCORD_E2E_API_URL || 'http://127.0.0.1:8080';
export const key = __ENV.CONCORD_E2E_KEY;
export const domain = __ENV.CONCORD_E2E_DOMAIN || 'example.test';

// accepted counts sends the API queued; limited counts sends a quota or rate
// limit refused (429 with a reason). Both are correct answers: the platform
// refusing volume past an organization's quota is the anti-spam design.
export const accepted = new Counter('concord_sends_accepted');
export const limited = new Counter('concord_sends_limited');

// SLO thresholds (deploy/observability/slos/concord-api.yaml): 99% of sends
// answered within 500 ms, 99.95% not answered 5xx. Any answer other than 202
// or 429 is a failure.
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
    'answered 202 queued or 429 with a reason': (r) =>
      (r.status === 202 && String(r.body).includes('"queued"')) ||
      (r.status === 429 && /"reason"\s*:\s*"(QUOTA_EXCEEDED|RATE_LIMITED)"/.test(String(r.body))),
  });
  return res;
}
