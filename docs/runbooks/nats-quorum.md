# Runbook: NATS JetStream Quorum Loss

**Severity:** P2 (P1 if the outbox is also failing) · **Alert:** `concord_core_outbox_fallback_total` rate above zero; JetStream meta leader missing; stream replicas behind

## Symptoms

- The core is writing to `outbox_messages` instead of NATS.
- Workers idle while messages are accepted; consumer lag flat or growing.

## Impact

No mail is lost: intake falls back to the PostgreSQL outbox and replays on recovery. Delivery is delayed while workers cannot consume. Intake p99 rises by about 10 ms.

## Immediate mitigation

1. Count healthy NATS pods. With 2 of 3, quorum should hold; with 1, it cannot.
2. If pods are pending or crash-looping because a node or zone is gone, let Kubernetes reschedule them; confirm the PVCs can attach in the new location.
3. If the outbox table grows past 1 million rows or PostgreSQL disk is under pressure, lower marketing intake (`concordctl ops pool cap mkt --percent 0`) so the outbox holds transactional mail only.

## Diagnosis

- `nats server report jetstream` (from the `nats-box` pod): meta leader, per-server streams, lagging replicas.
- `nats stream info CONCORD_TX`: leader, replica state, last sequence.
- Disk full on a NATS node is the most common cause after node loss. Check volume usage.

## Fix

- Lagging replica that does not catch up: `nats stream cluster peer-remove <stream> <peer>`, then let it re-add and resync.
- No stream leader with a healthy quorum: `nats stream cluster step-down <stream>`.
- A server with a corrupted store: remove its PVC and pod; it rejoins empty and resyncs from the others. Never do this to two servers at once.
- Disk full: expand the volume by PR; review stream limits.

## Verification

- All streams show 3 current replicas and a leader.
- `concord_core_outbox_fallback_total` rate is zero and `outbox_messages` drains to empty (the relay preserves `Nats-Msg-Id`, so replays do not duplicate).
- Consumer lag returns to baseline; transactional end-to-end SLO recovering.
