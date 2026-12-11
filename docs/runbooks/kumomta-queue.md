# Runbook: KumoMTA Queue Growth, Deferrals & Node Drain

**Severity:** P1 if transactional mail is delayed; otherwise P2 · **Alerts:** `ConcordTransactionalE2ELatencyBurn` and `ConcordTransactionalE2ESlow` (transactional end to end), `ConcordISPDeferralsHigh` (`concord_isp_deferral_ratio > 15%` for 10 min), spool disk above 80%, a KumoMTA pod not ready

## Symptoms

- Scheduled-queue depth rising for one destination (for example Gmail) or for all.
- `421 4.7.0` or `451 4.7.x` responses from one provider.

## Impact

Mail is delayed, not lost: it waits in the NVMe spool and retries. Sustained deferrals from a major provider mean reputation trouble for that pool.

## Immediate mitigation

1. **One provider deferring:** confirm that automatic shaping has reduced the rate (`shaping` dashboard). Do not raise limits to push through. If the pool is `mkt`, pause marketing to that provider: `concordctl ops pool suspend mkt --destination gmail --for 1h`.
2. **All destinations slow:** check DNS resolution first (Unbound health, [dns-drift.md](./dns-drift.md)), then outbound port 25 reachability from the mail nodes (provider-side block).
3. **Spool disk filling:** stop new marketing injection (`concordctl ops pool cap mkt --percent 0`). Transactional continues.
4. **Node lost:** nothing to do immediately. Mail queued on that node is re-injected by the worker after 15 min for any message without a final event.

## Diagnosis

- Deferral reasons by provider and pool (KumoMTA logs in Loki, `smtp_code` and `enhanced_code`).
- Which tenants and campaigns make up the deferred volume; recent complaint and bounce ratios.
- Google Postmaster Tools reputation and Microsoft SNDS status for the pool's IPs.
- DNSBL status ([ip-blocklisted.md](./ip-blocklisted.md)).

## Fix

- Reputation-driven deferrals: reduce the pool's daily caps to the last level that delivered cleanly, find and stop the sender causing complaints ([tenant-abuse.md](./tenant-abuse.md)), and let the warmup scheduler raise volume again.
- Provider-side network block: open a ticket with the hosting provider; shift traffic to the second subnet.

### Planned node drain (upgrade or replacement)

`concordctl ops roll kumomta --node <n>` is not implemented yet; follow [OPERATIONS.md, "Rolling KumoMTA"](../OPERATIONS.md#rolling-kumomta).

1. Check the node's ready queues with `kcli queue-summary` and wait until they are small.
2. Delete the node's pod (or replace the node). Its IPs, PTRs, and EHLO names stay bound to the node's addresses; the spool volume follows the node, and a replaced node needs its volume and Floating IPs back first.
3. Wait until the pod is `Ready` and a test message delivers before the next node.

## Verification

- Queue depth falling; deferral ratio under 5% per provider.
- Transactional end-to-end p99 under 1 s.
- Seed-inbox test for the pool shows Inbox placement.
