# ADR-024: Observability Stack — OTel Collector, VictoriaMetrics/Grafana LGTM, Pyroscope & SLOs-as-Code

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-012

## Context

ADR-012 defined *what* to observe. This ADR fixes *how* the stack is deployed and kept as code, so dashboards, alerts, and SLOs are never hand-edited in a UI and lost.

## Decision

1. **Instrumentation:** the OpenTelemetry Go SDK (traces + metrics) with `otelconnect` interceptors on every ConnectRPC client/server, `otelhttp`, `otelpgx`, and NATS header propagation. Metrics use OTel and are exported to Prometheus format. Logs use `log/slog` JSON with the PII-redaction handler and `trace_id`/`span_id` injected. Every service exposes `/livez`, `/readyz`, `/metrics`, and `pprof` on a separate internal-only port.
2. **Pipeline:** an **OpenTelemetry Collector** DaemonSet (agent) plus a gateway Deployment for tail sampling (100% errors/slow, 1–5% healthy bulk) and attribute redaction.
3. **Backends:** **VictoriaMetrics** (single binary at Tier S, cluster at Tier L; Prometheus-compatible and far lighter on RAM), **Grafana Loki** (logs), **Grafana Tempo** (traces), **Grafana Pyroscope** (continuous profiling via Go pprof push), **Grafana** UI, and **Alertmanager** (PagerDuty/Slack).
4. **As code:** dashboards are JSON generated with **Grafana Foundation SDK (Go)** under `deploy/observability/dashboards`. Alert and recording rules are `PrometheusRule` YAML. SLOs are defined with **Sloth** (`deploy/observability/slos/*.yaml`) to generate multi-window, multi-burn-rate alerts. Rule files are unit-tested in CI with `promtool test rules`.
5. **Synthetic monitoring:** Grafana Synthetic/Blackbox exporter probes for API, MCP, SMTP banner and STARTTLS, IMAP, MTA-STS policy URLs, and an end-to-end "send-and-receive" canary every 5 min.

## Alternatives Considered

- **Prometheus server:** The standard, but VictoriaMetrics uses several times less memory and disk at equal cardinality and is drop-in compatible.
- **Hosted SaaS (Datadog, New Relic):** Fast to adopt, but costly at email-event volume and requires shipping metadata off-premise.

## Consequences

- **Positive:** One click from an alert to a trace to logs to a profile. Every dashboard and alert is reviewed in a PR and reproducible per environment. Light resource footprint.
- **Negative / Mitigations:** Several backends to operate, all installed via Helm through Argo CD, with retention tuned per tier (metrics 30 d, logs 14 d, traces 7 d by default).
