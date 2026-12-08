// Smoke: a short, low-rate run that stays inside a new organization's daily
// cap, so every send should be accepted. Fails on an SLO breach or when
// nothing was accepted (make load-smoke; e2e.yml).
import { send, requireKey, thresholds } from './lib.js';

export const options = {
  scenarios: {
    smoke: {
      executor: 'constant-arrival-rate',
      rate: 1,
      timeUnit: '1s',
      duration: '30s',
      preAllocatedVUs: 2,
      maxVUs: 5,
    },
  },
  thresholds: { ...thresholds, concord_sends_accepted: ['count>0'] },
};

export function setup() {
  requireKey();
}

export default function () {
  send('smoke');
}
