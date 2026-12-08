# Runbook: Egress IP Warmup

**Severity:** P3 (planned work); P2 when sends wait on warmup caps longer than a day · **Trigger:** a new egress IP, a pool that stalls (`concord_warmup_decisions_total{verdict="hold"}` or `back_off` for several days), tenants reporting `RATE_LIMITED` with a `retry_after` up to midnight UTC

How warmup works: [DELIVERABILITY.md §4.2](../DELIVERABILITY.md#42-automated-warmup-no-operator-spreadsheets).

## Symptoms

- Sends to one ISP family are refused with `RATE_LIMITED` and `Retry-After` until the next UTC midnight; other families still send.
- `concord-core egress list` shows the pool's IPs `warming` at the same stage for several days.
- Sends fail with `UNAVAILABLE` from the warmup gate: the declared inventory has not been synced yet (check the core's logs for `egress inventory sync failed`).

## Impact

Mail to the capped family waits and is retried by the sender; nothing is lost. A pool whose IPs are all paused, draining or retired has a cap of 0 and sends nothing.

## Immediate mitigation

1. Never raise a cap or mark an IP `active` early to clear a backlog: a cold IP that sends too much is blocked by the ISP for days.
2. If the pool has a warm IP available, add it to the inventory as `active`: a pool with an active IP is not capped by the core.

## Diagnosis

1. `concord-core egress list`: stage, status and today's cap per IP.
2. Why the pool holds: the previous UTC day had a hard-bounce rate ≥ 2%, complaints ≥ 0.05%, deferrals ≥ 5%, or fewer than 100 final outcomes. Too little traffic is the usual cause for a new pool; bounces and deferrals point at the tenants or the ISP.
3. `back_off` means a trip threshold was crossed: check the breakers of the pool's tenants ([breaker-tripped.md](./breaker-tripped.md)) and the ISP's deferral texts in KumoMTA.
4. Check PTR = A = EHLO for each IP (`deploy/dns`) and DNSBL status ([ip-blocklisted.md](./ip-blocklisted.md)).

## Fix

**Add an IP.** Nothing is configured by hand:

1. Add its hostname to `egress_reserved` in `deploy/infra/envs/<env>/egress.auto.tfvars.json`; the apply allocates the Floating IP and sets its PTR (output `egress_addresses`). After the checks of [bootstrap step 2](./bootstrap.md#2-checking-an-address-before-accepting-it), move it into the inventory with that address: `deploy/dns` then publishes its A record and SPF entry (`scripts/check-egress-dns.sh` fails if anything is missing).
2. Add it to the `egressInventory` Helm value of `concord-core` in `deploy/gitops` with `status: warming` (or `active` when it is already warm elsewhere) and merge. The rollout syncs it into the store; `concord-core egress sync` does it at once.
3. Render the KumoMTA files from the synced inventory and ship them through the KumoMTA config pipeline: `concord-core egress render -file egress` and `concord-core egress render -file shaping` (re-render after each daily decision, as the per-source rates follow the stage).

**Pause, drain or retire an IP.** Change its `status` in the inventory (or remove it: removed IPs are retired). A resumed IP continues at the stage it reached.

**Stalled pool.** Fix the cause from the diagnosis (bad tenant lists, ISP blocks). Low volume resolves itself once enough mail flows; do not skip stages.

## Verification

- `concord-core egress list` shows the stage advancing one step per clean day.
- `concord_warmup_decisions_total{verdict="advance"}` increases daily for the pool.
- No `RATE_LIMITED` refusals from the warmup gate once every IP in the pool is `active`.
