// Reading the core's Prometheus exposition text, free of k6 imports so
// metrics.test.js can run it under plain node (make load-lib-test).

const rpcDurationPrefix = 'rpc_server_call_duration_seconds_';

// readRpcCounts returns, summed over every label set of the RPC method, how
// many calls the core served and how many of them took at most the budget.
// budgetLe is the histogram boundary as the exposition prints it ("0.002"):
// the budget must be one of the core's bucket boundaries
// (internal/platform/telemetry/views.go), or within stays 0 and the check
// fails loudly instead of passing.
export function readRpcCounts(metricsText, rpcMethod, budgetLe) {
  const budgetBucket = `le="${budgetLe}"`;
  let total = 0;
  let within = 0;
  for (const line of metricsText.split('\n')) {
    if (!line.startsWith(rpcDurationPrefix) || !line.includes(`rpc_method="${rpcMethod}"`)) {
      continue;
    }
    const value = Number(line.slice(line.lastIndexOf(' ') + 1));
    if (line.startsWith(`${rpcDurationPrefix}count{`)) {
      total += value;
    } else if (line.startsWith(`${rpcDurationPrefix}bucket{`) && line.includes(budgetBucket)) {
      within += value;
    }
  }
  return { total, within };
}

// withinBudgetRatio returns the share of calls within the budget between two
// readings (before may be omitted to count from the core's start), or null
// when no call was served in between: nothing to judge.
export function withinBudgetRatio(after, before = { total: 0, within: 0 }) {
  const total = after.total - before.total;
  if (!(total > 0)) {
    return null;
  }
  return (after.within - before.within) / total;
}
