// Full: a ramping run of the send path (make load; nightly.yml). Rates come
// from the environment so the same scenario serves the compose stack and a
// sized cluster:
//   LOAD_RATE      peak sends per second (default 50)
//   LOAD_DURATION  time held at the peak (default 5m)
//
// A new organization is on probation with a small daily cap, so on the
// compose stack most sends past the first hundred are refused with 429. They
// still run authentication, idempotency and every policy gate up to the
// quota, and they must meet the same latency SLO. Measuring accepted
// throughput needs an organization whose quota covers the run.
//
// Teardown also checks the core-side send SLO (99% of SendMessage RPCs within
// 35 ms, read from the core's own histogram), so it needs a fresh stack.
import { send, requireKey, thresholds, coreSendThresholds, reportCoreSendRatio } from './lib.js';

const rate = Number(__ENV.LOAD_RATE || 50);
const hold = __ENV.LOAD_DURATION || '5m';

export const options = {
  scenarios: {
    ramp: {
      executor: 'ramping-arrival-rate',
      startRate: 1,
      timeUnit: '1s',
      preAllocatedVUs: Math.max(10, rate),
      maxVUs: rate * 4,
      stages: [
        { target: rate, duration: '1m' },
        { target: rate, duration: hold },
        { target: 0, duration: '30s' },
      ],
    },
  },
  thresholds: { ...thresholds, ...coreSendThresholds, concord_sends_accepted: ['count>0'] },
};

export function setup() {
  requireKey();
}

export default function () {
  send('full');
}

export function teardown() {
  reportCoreSendRatio();
}
