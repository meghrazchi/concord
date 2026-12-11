// Run with: make load-lib-test (node --test).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readRpcCounts, withinBudgetRatio } from './metrics.js';

const authenticate = 'concord.core.v1.CredentialService/Authenticate';
const send = 'concord.core.v1.MessageService/SendMessage';

function histogram(method, status, { le001, le002, count }) {
  const labels = `rpc_method="${method}",rpc_response_status_code="${status}"`;
  return [
    `rpc_server_call_duration_seconds_bucket{${labels},le="0.001"} ${le001}`,
    `rpc_server_call_duration_seconds_bucket{${labels},le="0.002"} ${le002}`,
    `rpc_server_call_duration_seconds_bucket{${labels},le="+Inf"} ${count}`,
    `rpc_server_call_duration_seconds_sum{${labels}} 1.5`,
    `rpc_server_call_duration_seconds_count{${labels}} ${count}`,
  ].join('\n');
}

const text = [
  '# TYPE rpc_server_call_duration_seconds histogram',
  histogram(authenticate, 'OK', { le001: 90, le002: 98, count: 100 }),
  histogram(authenticate, 'UNAUTHENTICATED', { le001: 1, le002: 2, count: 2 }),
  histogram(send, 'OK', { le001: 0, le002: 0, count: 50 }),
].join('\n');

test('sums every label set of the method and ignores other methods', () => {
  assert.deepEqual(readRpcCounts(text, authenticate, '0.002'), { total: 102, within: 100 });
  assert.deepEqual(readRpcCounts(text, authenticate, '0.001'), { total: 102, within: 91 });
});

test('a budget that is not a bucket boundary counts nothing within', () => {
  assert.deepEqual(readRpcCounts(text, authenticate, '0.0025'), { total: 102, within: 0 });
});

test('a method with no samples reads zero and has no ratio', () => {
  const none = readRpcCounts(text, 'concord.core.v1.UsageService/GetUsage', '0.002');
  assert.deepEqual(none, { total: 0, within: 0 });
  assert.equal(withinBudgetRatio(none), null);
});

test('the ratio covers only the calls between the two readings', () => {
  const before = { total: 100, within: 50 };
  const after = { total: 300, within: 248 };
  assert.equal(withinBudgetRatio(after, before), 0.99);
});

test('no new calls between the readings has no ratio', () => {
  const reading = { total: 100, within: 100 };
  assert.equal(withinBudgetRatio(reading, reading), null);
});
