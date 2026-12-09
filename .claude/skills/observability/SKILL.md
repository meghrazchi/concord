---
name: observability
description: Observability standards for Concord Go services — OpenTelemetry traces and metrics, slog structured logging with PII redaction, health endpoints, SLOs, alerts, and dashboards-as-code. Use when adding a new service, endpoint, RPC, queue consumer, or background job, when instrumenting code, defining alerts or SLOs, or debugging production issues.
---

# Concord observability skill

Goal: any message can be followed from intake to the remote MTA's `250 OK` in one trace, every alert links to a runbook, and no PII reaches telemetry.

## 1. Every service must have

- `internal/platform/telemetry.Init(ctx, serviceName)` at startup: OTel TracerProvider + MeterProvider (OTLP to the collector), W3C `traceparent` + baggage propagators, `service.name`, `service.version`, `deployment.environment` resource attributes.
- `internal/platform/logging.New()`: `slog` JSON handler with the redaction wrapper and `trace_id`/`span_id` injected from context.
- Internal admin port (`:9090`): `/livez`, `/readyz`, `/metrics`, `/debug/pprof/*`. It is never exposed publicly (NetworkPolicy).
- Pyroscope push profiling enabled in staging and prod.

## 2. Tracing rules

- HTTP via `otelhttp`, Connect via `otelconnect` interceptors, PostgreSQL via `otelpgx`, Valkey via the client's OTel hook. `service.Run` wraps every public handler in `telemetry.Provider.HTTPHandler`; the core mounts `ConnectServerInterceptor`, adapters use `ConnectClientInterceptor`. Public services start a new trace per request (the caller's `traceparent` is only a link); internal ones set `TrustTraceContext`.
- **NATS:** inject `traceparent` into message headers on publish and extract it on consume. Use span links (not parent) for batch consumers.
- **KumoMTA:** pass `X-Concord-Trace-ID` in injection metadata and re-attach it when the delivery webhook arrives.
- Span names are low-cardinality (`core.SendMessage`, `smtp.DATA`, `kumo.inject`). Put IDs in attributes: `concord.org_id`, `concord.message_id`, `concord.stream`, `smtp.code`.
- Every span that ends in error calls `span.RecordError(err)` and `span.SetStatus(codes.Error, …)`. The `spancheck` linter enforces `End()`.

## 3. Metrics rules

- Name: `concord_<subsystem>_<name>_<unit>` (e.g. `concord_core_send_duration_seconds`, `concord_smtp_sessions_active`).
- **RED** for every request path (rate, errors, duration histogram) and **USE** for pools and queues (utilization, saturation, errors).
- Label cardinality budget: `org_id` is **not** a metric label (use exemplars or traces). Allowed: `stream`, `pool` (the class: `probation`, `tx`, `mkt`, `dedicated`; never `ded_<org>`), `isp`, `code_class`, `rpc`, outcomes and reasons from closed sets.
- **Denied attribute keys** (`telemetry.DeniedAttribute`): personal data (email, recipient, subject, body), secrets (token, key, password, authorization), tenant and object identifiers (any `*_id`, org, user, domain, host), raw request data (`url.path`, query, user agent) and network addresses and ports. The meter provider drops them at run time; `TestInstrumentsFollowTheMetricRules` fails the build when Concord code records one. A reviewed exception goes in `allowedAttributes` with why its values are bounded (today only `ip` on `concord_ip_dnsbl_listed`, the platform's own egress IPs).
- **Buckets:** every histogram has explicit boundaries. Duration histograms declare `metric.WithUnit("s")` and size histograms `"By"`; `telemetry.WithCentralBuckets` (applied by `Setup`) then gives them `BucketsForUnit` (seconds 0.005…300 including every SLO threshold; ms ×1000; bytes 64 B…64 MiB). Pass `metric.WithExplicitBucketBoundaries` only for a different scale (sub-millisecond checks) or a unit without central buckets (ratios). Add a bucket to `durationSeconds` when a new SLO or alert threshold needs one. Tests that build their own `sdkmetric.MeterProvider` wrap it with `WithCentralBuckets` and pass `sdkmetric.WithView(telemetry.View)`.
- Request metrics (do not reinvent them): `http_server_request_duration_seconds{http_request_method,http_response_status_code,http_route}` on every public server (routes are templates: a handler whose mux sits below request-copying middleware calls `telemetry.SetHTTPRoute`), and `rpc_server_call_duration_seconds{rpc_method,rpc_response_status_code,error_type}` on the core (`rpc_method` is `package.Service/Method`; codes are upper case, `OK` on success).
- Deliverability metrics: `concord_isp_delivery_results_total{isp,pool,outcome}` (ISP deferral ratio = `deferred` share), `concord_domain_hard_bounce_ratio_24h` and `concord_domain_complaint_ratio_24h` (histograms by `stream`, no domain label), `concord_tls_rpt_failure_total{policy_type,result_type}`, `concord_ip_dnsbl_listed{ip,rbl}`, and `concord_tx_e2e_duration_seconds` for the transactional end-to-end SLO.

## 4. Logging rules

- Key-value pairs only, snake_case keys, static messages (`sloglint` enforces this). Log at the boundary where context is richest, once per error.
- **Never log:** subjects, bodies, template variables, full recipient local-parts (use `sha256prefix@domain`), credentials, tokens, DKIM material, IPs of end users in webmail (hash them).
- Levels: `ERROR` = needs human action, `WARN` = degraded but handled, `INFO` = lifecycle and business events, `DEBUG` off in prod.

## 5. SLOs, alerts, dashboards (as code)

- SLOs go in `deploy/observability/slos/<service>.yaml` (Sloth): availability and latency per user-facing path. Multi-window burn-rate alerts are generated from them.
- Alert rules are `PrometheusRule` YAML with `runbook_url`, `severity`, and `summary`, unit-tested with `promtool test rules`.
- Dashboards are Go code (Grafana Foundation SDK) in `deploy/observability/tools/dashboards`, generated as JSON into `deploy/observability/dashboards`. Each service has a RED overview, dependencies, and saturation panels.
- New user-facing feature means an SLO, a burn alert, a dashboard row, and a runbook stub in `docs/runbooks/`.
- Every alert has `severity`, `priority` (P1–P3), `summary` and a `runbook_url` to one existing runbook. Rules and dashboards may only read metrics the code exports (or a recorded rule, or a prefix in `deploy/observability/external-metrics.txt`). A histogram exports the central boundaries of its unit (`telemetry.BucketsForUnit`: `s`, `ms`, `By`, read by the checker from `internal/platform/telemetry/views.go`), its own `metric.WithExplicitBucketBoundaries`, or else the SDK defaults; a rule may select only an `le` the code exports, so a latency SLO needs a bucket at its threshold. The `otelhttp` (`http_server_*`) and `otelconnect` (`rpc_server_*`, `rpc_client_*`) series are known to the checker; `http_server_request_duration_seconds` keeps otelhttp's semantic-convention buckets (no 35 ms). `make observability` regenerates; `scripts/check-observability.sh` (lint, preflight, CI) enforces all of it ([OPERATIONS.md](../../../docs/OPERATIONS.md#alerts-slos-and-dashboards-as-code)).

## 6. Verification

- Integration tests assert key spans and metrics with the OTel `tracetest` in-memory exporter and `sdk/metric` manual reader.
- In the e2e environment, check that a send produces one connected trace across api → core → NATS → worker → KumoMTA webhook.
