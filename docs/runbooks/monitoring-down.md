# Runbook: Monitoring Down (Dead Man's Switch)

**Severity:** P1 · **Trigger:** the external heartbeat service pages because the always-firing `Watchdog` alert stopped arriving

## Symptoms

- The heartbeat service pages; Grafana or Alertmanager may be unreachable.
- No other alerts arrive, even for known problems.

## Impact

Concord itself may be healthy, but nobody would be paged for a real incident. Treat it as a P1 until alerting works again.

## Immediate mitigation

1. Check the customer-facing paths by hand: the status page canaries, an API request, an SMTP banner.
2. Check the monitoring namespace: VictoriaMetrics (or Prometheus), Alertmanager, and the rule evaluator pods.
3. Until alerting is back, the on-call watches the dashboards actively.

## Diagnosis

1. Is the `Watchdog` alert firing in the rule evaluator? If not, the evaluator or its rule loading is broken (`deploy/observability/rules`).
2. Is it firing but not delivered? Alertmanager or its route to the heartbeat service is broken (`deploy/infra/oncall/`).
3. Is the heartbeat integration itself failing (expired token)?

## Fix

| Finding | Action |
| :--- | :--- |
| Evaluator or storage down | Restore it through Argo CD; check its disk |
| Rule file rejected | Revert the rule change; `scripts/check-observability.sh` should have caught it, so add the missing check |
| Alertmanager route or token | Fix it through OpenTofu |

## Verification

- The heartbeat service shows the `Watchdog` arriving again.
- A test alert reaches the pager.
