# Operations Guide — On-Call, Incidents, Backups, Disaster Recovery & Upgrades

> Decisions: [ADR-010](./adr/ADR-010-high-availability-performance-and-resilience.md) · [ADR-024](./adr/ADR-024-observability-stack-lgtm-and-slos-as-code.md) · [ADR-025](./adr/ADR-025-backup-disaster-recovery-and-region-strategy.md) · [ADR-026](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md) · Related: [DEPLOYMENT.md](./DEPLOYMENT.md) · [SECURITY_AND_OBSERVABILITY.md](../SECURITY_AND_OBSERVABILITY.md)

This guide covers what happens after deployment: who is paged, what they do, how data is protected, and how the platform is upgraded. Everything here is code or a scheduled job unless it says otherwise.

## 1. On-call and paging

| Severity | Definition | Response | Channel |
| :--- | :--- | :--- | :--- |
| **P1** | Customer mail is not flowing, data is at risk, an egress IP is blocklisted, or a security incident is in progress | Page primary; ack in 5 min; secondary paged after 10 min | Pager + incident channel + status page |
| **P2** | An SLO is burning fast, or redundancy is lost (one replica or zone down) | Page during business hours, ticket otherwise; ack in 30 min | Pager (business hours) |
| **P3** | Slow burn, capacity warning, certificate within 14 days of expiry | Ticket, handled in the next working day | Issue tracker |

- Alerts come only from SLO burn rates (Sloth), the deliverability checks, and a short list of cause-based alerts in [SECURITY_AND_OBSERVABILITY.md Part II §4](../SECURITY_AND_OBSERVABILITY.md#4-golden-signals-prometheus-metrics--alerting-matrix). An alert without a `runbook_url` fails CI ([Alerts, SLOs and dashboards](#alerts-slos-and-dashboards-as-code)).
- Alertmanager's routing by priority is in `deploy/gitops` ([Where alerts go](#where-alerts-go)). The rota and escalation policy are managed by OpenTofu (`deploy/infra/oncall/`) once the paging vendor is chosen (bootstrap step 9); the module is created with that vendor's provider and does not exist yet. Until then the rota lives in the vendor's console and its export is attached to the bootstrap record. The rota needs at least four people for sustainable 24×7 cover; until then, P1 pages around the clock and P2 waits for business hours.
- A dead-man's-switch alert (`Watchdog`) fires continuously to an external heartbeat service. If the monitoring stack itself dies, the heartbeat service pages.

### Where alerts go

vmalert (two replicas) evaluates every `PrometheusRule` of `deploy/observability` and sends to all three Alertmanager replicas, which deduplicate through gossip, so each notification goes out once while any replica lives. The routing is code: `alertmanager.config` in `deploy/gitops/platform/victoria-metrics.values.yaml` ([DEPLOYMENT.md §4](./DEPLOYMENT.md#observability-backends)).

| Alert | Receiver | Destination |
| :--- | :--- | :--- |
| `Watchdog` (always firing) | `heartbeat` | The external heartbeat check, every minute; it pages when the pings stop ([monitoring-down.md](./runbooks/monitoring-down.md)) |
| `priority="P1"` | `page-p1` | The pager (primary, escalating to secondary) and the incident channel, repeated hourly |
| `priority="P2"` | `page-p2` in business hours (Monday to Friday, 07:00 to 17:00 UTC), `ticket` otherwise | The pager; the issue tracker |
| `priority="P3"` | `ticket` | The issue tracker, repeated daily |
| No priority: `severity="critical"` / anything else | `page-p1` / `ticket` | Every Concord alert has a priority (checked in CI); this catches anything else |

Inhibitions: `ConcordServiceDown` for a job silences that job's other alerts (instances, restarts), its SLO burns (`sloth_service`) and its synthetic probe; `ConcordPostgresDown` silences `ConcordPostgresReplicationLag`; a critical alert silences the warning of the same alert (Sloth's page and ticket windows). Grafana shows Alertmanager as a datasource for silences.

Receiver URLs are never in Git. Each is a file of the `alertmanager-receivers` Secret (ExternalSecret of OpenBao `concord/monitoring/alertmanager`, keys `pager_url`, `incident_chat_url`, `ticket_url`, `heartbeat_url`) mounted at `/etc/vm/secrets/alertmanager-receivers/` and read with `url_file`, so a rotation is a change in OpenBao only (ESO refreshes within the hour; the config reloader picks the file up).

**Adding a receiver** (a new team channel, a second pager):

1. Write its URL into OpenBao under `concord/monitoring/alertmanager` (a new property).
2. In `deploy/gitops/observability/externalsecrets.yaml`, add a `data` entry for that property to `alertmanager-receivers`.
3. In `victoria-metrics.values.yaml`, add the receiver (`webhook_configs` with `url_file: /etc/vm/secrets/alertmanager-receivers/<key>`, or the vendor's `*_file` field) and a route with its matchers; keep the Watchdog route first.
4. Run `make helm-check`. `scripts/check-alertmanager.sh` fails when amtool rejects the configuration, when the Watchdog, P1, P2 or P3 no longer reach their receivers, or when a receiver reads a file that no mounted ExternalSecret writes; extend its route table when the policy above changes, in the same pull request as this section.

### Alerts, SLOs and dashboards (as code)

Everything lives in `deploy/observability` ([ADR-024](./adr/ADR-024-observability-stack-lgtm-and-slos-as-code.md)) and is never edited in a UI:

| Path | What | Edited by |
| :--- | :--- | :--- |
| `slos/*.yaml` | Sloth SLO specs, one file per service | hand |
| `rules/slo/*.yaml` | `PrometheusRule`s generated from the specs (recording rules and multi-window, multi-burn-rate alerts) | `make observability` |
| `rules/alerts/*.yaml` | Cause-based `PrometheusRule`s | hand |
| `tests/*.yaml` | `promtool test rules` unit tests of the key alerts and of one generated SLO | hand |
| `dashboards/*.json` | Grafana dashboards: golden signals per service, deliverability, SLOs | `make observability` (Go code in `tools/dashboards`, Grafana Foundation SDK) |
| `probes/probes.yaml` | Blackbox `Probe`s (`job="concord-synthetic"`, `probe=api\|mcp\|smtp`) and the exporter's modules | hand |
| `scrape/podmonitor.yaml` | Scrape of every service's admin port; `job` is the chart name (`concord-core`, …) | hand |
| `collector/` | OpenTelemetry Collector agent and gateway configs, with the PII redaction in `pii.yaml` | hand |
| `external-metrics.txt` | Metric prefixes of third-party exporters the rules may use (the `otelhttp` and `otelconnect` series are known to the checker) | hand |

Every alert carries `severity` (`critical` pages, `warning` opens a ticket, `none` only for the dead man's switch), `priority` (P1 to P3 as in the table above), `summary` and a `runbook_url` to one file in `docs/runbooks/`. `scripts/check-observability.sh` runs in `make lint`, preflight and CI, and fails when:

- an alert lacks one of those, or its runbook does not exist or lacks the standard sections;
- a rule or a dashboard reads a metric that no instrument in `internal/`, `cmd/` or `pkg/` exports (with the OpenTelemetry exporter's `_total`, unit and histogram suffixes), that no rule records, and that no allow-listed exporter provides, or selects a histogram bucket (`le`) the code does not export (the histograms use the OpenTelemetry default boundaries 0, 5, 10, … seconds);
- a `probe_*` selector names a job or probe that no `Probe` defines;
- `promtool check rules` or `promtool test rules` fails (promtool is pinned in `deploy/observability/tools/go.mod`, Sloth in the Makefile);
- the generated SLO rules or dashboards differ from what `make observability` writes;
- the collector configs do not validate, a trace or log pipeline lacks the redaction processors, or the agent's log pipeline lets an address, key or token from `collector/testdata/pod.log` through (pinned `otelcol-contrib` via `scripts/hooks/tool.sh`).

Renaming a metric in Go therefore fails preflight until the rules and dashboards follow.

| Service | SLO (30 d) | SLI | Burn alert (page → priority) |
| :--- | :--- | :--- | :--- |
| `concord-api` | Send API availability 99.95% | `POST /v1/send/*` requests not answered 5xx (`http_server_request_duration_seconds`; the probes stay as `ConcordProbeAPIFailing` and `ConcordProbeAPISlow`) | `ConcordAPIAvailabilityBurn` → P1 |
| `concord-api` | Send API latency 99% | `POST /v1/send/*` requests answered within 500 ms | `ConcordAPILatencyBurn` → P1 |
| `concord-smtp` | Submission availability 99.95% | Messages not answered 4xx (`code_class`; includes tenant `452` limits until smtpd labels the cause) | `ConcordSMTPSubmissionBurn` → P1 |
| `concord-mcp` | Tool availability 99.9% | Tool calls not failing with `INTERNAL` or `UNAVAILABLE` | `ConcordMCPToolAvailabilityBurn` → P2 |
| `concord-worker` | Delivery availability 99.9% | Queue entries not ending `error`, `exhausted` or `rejected` | `ConcordDeliveryAvailabilityBurn` → P1 |
| `concord-worker` | Transactional handoff 99% | Entries handed to the MTA within 5 s (the worker's stage; the 1 s end-to-end target is the core's) | `ConcordTransactionalHandoffLatencyBurn` → P1 |
| `concord-core` | RPC availability 99.95% | RPCs not failing with `INTERNAL`, `UNKNOWN`, `UNAVAILABLE` or `DATA_LOSS` (`rpc_server_call_duration_seconds`) | `ConcordCoreRPCAvailabilityBurn` → P1 |
| `concord-core` | SendMessage latency 99% | `SendMessage` answered within 35 ms | `ConcordSendMessageLatencyBurn` → P2 |
| `concord-core` | Transactional end to end 99% | Accepted to the remote MTA within 1 s (`concord_tx_e2e_duration_seconds`) | `ConcordTransactionalE2ELatencyBurn` → P1 |
| `concord-core` | Outbox relay 99.99% | Entries published before their attempts ran out | `ConcordOutboxRelayBurn` → P1 |
| `concord-core` | Webhook dispatch 99.9% | Attempts not failing inside Concord | `ConcordWebhookDispatchBurn` → P2 |
| `concord-core` | DNS verification 99% | Checks not left unresolved by lookup errors | `ConcordDNSVerificationBurn` → P2 |

Every SLO also has a ticket alert (slow burn, P3). The alerting matrix's `concord_tx_e2e_duration_seconds`, `concord_isp_deferral_ratio` (recorded from `concord_isp_delivery_results_total`) and `concord_tls_rpt_failure_total` rows are `ConcordTransactionalE2ESlow`, `ConcordISPDeferralsHigh` and `ConcordTLSRPTFailures`. `concord_domain_*_ratio_24h` have no alert: the breakers act on them in code. Rows whose metric the code does not export yet have no rule: `concord_clamav_signature_age_seconds`, `concord_cert_expiry_seconds` (cert-manager's and the probes' expiry metrics are used instead) and `concord_backup_last_verified_seconds`.

## 2. Incident process

1. **Declare:** the on-call engineer runs `/incident` in chat. This opens a channel, creates the timeline document, and sets the status page to "Investigating" for the affected component.
2. **Roles:** incident commander (decides), operations lead (acts), communications lead (status page and customer mail every 30 min for P1).
3. **Stabilize first:** roll back (revert the digest PR or abort the canary), fail over, or shed load. Root-cause analysis waits until customers are safe.
4. **Close:** the status page is resolved, and a blameless postmortem is published within 5 working days from `docs/runbooks/postmortem-template.md`. Action items become tracked issues with owners.
5. **Security incidents** add: evidence preservation (snapshot volumes, export audit logs), credential rotation, and the breach-notification clock in [COMPLIANCE.md §5](./COMPLIANCE.md#5-security-incidents--breach-notification).

### Runbook index (`docs/runbooks/`)

Each runbook has the same sections: symptoms, impact, immediate mitigation, diagnosis queries (Grafana links), fix, verification. These are written in the phase that introduces the component and are required by the Phase 7 exit.

| Runbook | Trigger |
| :--- | :--- |
| `bootstrap.md` | Day-0 manual steps and their owners ([PLAN.md §9](../PLAN.md#9-day-0-steps-that-cannot-be-automated)) |
| `ip-blocklisted.md` | `ConcordEgressIPBlocklisted` (`concord_ip_dnsbl_listed == 1`), `ConcordDNSBLWatchdogBlind`: confirm the quarantine, find the tenant, delist, `concord-core egress release` |
| `dmarc-failure-spike.md` | `concord_feedback_dmarc_platform_failures_total` grows, `dmarc_failures` breaker warnings: find the broken DKIM or return-path record or the platform fault |
| `tenant-abuse.md` | Breaker trip, anomaly hold, external complaint: suspend, preserve evidence, notify |
| `breaker-tripped.md` | `SENDING_PAUSED` for a tenant, `concord_reputation_breaker_transitions_total{to="open"}`: diagnose, `concord-core reputation reset` after remediation |
| `ip-warmup.md` | New egress IP, stalled warmup (`concord_warmup_decisions_total`), sends waiting on warmup caps |
| `core-degraded.md` | Mail Core error rate or latency SLO burn, `ConcordAPIAvailabilityBurn`, `ConcordAPILatencyBurn`, `ConcordCoreRPCAvailabilityBurn`, `ConcordSendMessageLatencyBurn`, `ConcordProbeAPIFailing`, `ConcordProbeAPISlow` |
| `delivery-queue.md` | `ConcordWorkerCoreErrors`, `ConcordOutboxRelayGivingUp`, `ConcordDeliveryDeadLettered`, delivery and outbox SLO burns: restore the core, replay dead letters |
| `webhook-dispatch.md` | `ConcordWebhookDispatchErrors`, `ConcordWebhookDispatchBurn`: endpoint lookups or signing secrets failing inside Concord |
| `smtp-submission.md` | `ConcordSMTPSubmissionBurn`, `ConcordProbeSMTPFailing`, `ConcordSMTPProxyHeadersRejected`, `ConcordSMTPProxyHeaderFailures`, AUTH failure spikes, connection caps |
| `mcp-degraded.md` | `ConcordMCPToolAvailabilityBurn`, `ConcordProbeMCPFailing` |
| `dkim-rotation.md` | `ConcordDKIMRotationFailing`, `ConcordDKIMRotationPublishFailing` |
| `delegated-dkim.md` | `ConcordDelegatedDKIMPublishFailing` |
| `background-jobs.md` | `ConcordReputationErrors`, `ConcordBodyPurgeFailing`, `ConcordOrganizationPurgeFailing`, `ConcordUsageMeteringFailing` |
| `billing-export.md` | `ConcordBillingExportFailing`, `ConcordBillingExportStalled`, `ConcordBillingReconciliationDrift`: usage records not reaching the billing provider, or the ledger differing from `usage_daily` |
| `feedback-reports.md` | `ConcordFeedbackReportsDropped`: report addresses whose token does not match |
| `unsubscribe-failing.md` | `ConcordUnsubscribeFailing`: one-click unsubscribe not recorded |
| `service-down.md` | `ConcordServiceDown`, `ConcordServiceTargetsMissing`, `ConcordInstanceDown`, `ConcordDeploymentReplicasUnavailable`, `ConcordPodRestarting` |
| `monitoring-down.md` | The heartbeat service pages because `Watchdog` stopped arriving |
| `blob-store.md` | `ConcordBlobStoreUnavailable`, `ConcordBlobObjectCorrupt`, `ConcordBlobStoreErrors`: the message content bucket |
| `content-scorer.md` | `ConcordContentScorerUnavailable`: Rspamd unreachable or its circuit breaker open, probation mail refused |
| `postgres-failover.md` | CloudNativePG failover, replication lag, disk pressure, restore |
| `nats-quorum.md` | JetStream quorum loss, outbox fallback active, stream repair |
| `valkey-failover.md` | Failover, memory pressure, rate limiter in local-fallback mode |
| `kumomta-queue.md` | Queue growth, ISP deferrals (`ConcordISPDeferralsHigh`), transactional end to end (`ConcordTransactionalE2ESlow`, `ConcordTransactionalE2ELatencyBurn`), spool disk, node drain |
| `stalwart-mx.md` | Inbound rejections, IMAP outage, mailbox shard recovery |
| `clamav-down.md` | Scanner pool unhealthy (fail-closed deferrals), stale signatures |
| `dns-drift.md` | Platform record drift, customer domains degrading in bulk, DNSSEC/DANE rollover failure, `ConcordTLSRPTFailures` |
| `cert-expiry.md` | cert-manager renewal failure, TLSA mismatch |
| `keys-transit.md` | `ConcordKeysTransitUnavailable`, `ConcordKeysTransitRejected`: OpenBao Transit down, sealed or refusing the core; secrets and message content cannot be sealed or opened |
| `workload-identity.md` | `ConcordWorkloadCallRefused`, `ConcordWorkloadKeysUnavailable`: the core refuses calls by workload identity (no or invalid token, caller not on the allow-list) or cannot read the cluster's signing keys |
| `key-compromise.md` | DKIM key, KEK, API-key, or CI credential compromise: rotate and re-sign |
| `region-loss.md` | Rebuild in the secondary region |
| `deploy-rollback.md` | Failed canary, bad migration (expand/contract forward-fix) |

### Delivery queue

With `CONCORD_DISPATCH_DRIVER=nats` ([ADR-004](./adr/ADR-004-fair-share-queuing-nats-jetstream-and-valkey.md)) an accepted message takes this path:

1. Intake stores the message and an outbox entry in one transaction.
2. The core's outbox relay publishes `{org_id, message_id, stream}` to `CONCORD_TX` (`tx.instant.<org>`) or `CONCORD_MKT` (`mkt.batch.<org>.<campaign>`) with `Nats-Msg-Id` set to the message ID, and acknowledges the outbox entry only after JetStream acknowledged the publish. While NATS is down the entry stays in the outbox and is retried.
3. `concord-worker` pulls the entry through the organization's own durable consumer and calls `DeliveryService.DeliverMessage`. The core signs and relays the message; the worker never sees content or keys.
4. The worker acknowledges on success and redelivers after a doubling delay when recipients were deferred or the core failed. From attempt `CONCORD_WORKER_MAX_DELIVER` on, attempts are final and the core bounces what is still pending. The worker, not the server's max-deliveries limit, decides when to give up: a final attempt that ends without an answer from the core (core or database down, wrong token, rolling deploy, crash) is retried `CONCORD_WORKER_FINAL_RETRIES` more times. Only then, or for malformed entries and entries the core rejects, is the entry copied to `CONCORD_DLQ` (`dlq.<lane>.<org>`, header `Concord-Dlq-Reason`, kept 14 days) and terminated. If the copy fails the entry is redelivered instead.

The core creates or updates the three streams at startup. It refuses to change a stream whose retention or storage differs (that needs a migration by hand: drain, delete, restart the core). Signals: `concord_outbox_dispatches_total` (publishing), `concord_worker_deliveries_total{stream,outcome}`, `concord_worker_delivery_duration_seconds`, `concord_worker_inflight`, consumer lag per stream, and `CONCORD_DLQ` message count. An `exhausted` dead letter means the core never bounced its pending recipients, so no customer webhook was sent for them: alert on any growth of the `CONCORD_DLQ` message count and on `concord_worker_deliveries_total{outcome="exhausted"}`. Once the cause is fixed, replay with `concord-worker dlq-replay` (same environment as the worker; `-lane tx|mkt`, `-reason exhausted|rejected|any` with `exhausted` the default, `-limit N`, `-dry-run`). Replayed entries start again at attempt 1, and delivery skips recipients that already have an outcome. Each replay publish carries its own `Nats-Msg-Id`, so rerunning an interrupted replay does not enqueue an entry twice.

`DeliveryService` calls may take up to 5 minutes (`mailq.MaxDeliverCallTimeout`). The core serves that route with its own write deadline instead of the server-wide 30-second `WriteTimeout`. It stops the SMTP transaction ahead of the caller's deadline, and it records the outcome even when the caller has already gone, so a slow relay cannot cause a duplicate send.

### Scheduled sends

Schedules (`/v1/schedules`, [API.md §3a](./API.md#3a-scheduled-sends)) are rows in PostgreSQL that the core owns; `concord-scheduler` only asks for the ones that are due and runs them. The core leases a due schedule to one scheduler for `2m` and returns a fencing token, the schedule's `lease_epoch`. Every call that changes the schedule (`ExecuteScheduleRun`, `RenewScheduleLease`, completing a run) must name that epoch, and the store applies it only when the epoch is still current and the schedule is still `running`. A scheduler that stalled past its lease, or whose schedule was paused or canceled meanwhile, is answered `LEASE_STALE` and changes and sends nothing. As a second line, the run takes a lock on the schedule in the rate-limit Valkey (`30s`, renewed with the lease, owner = epoch); a lock held by another epoch is also `LEASE_STALE`, and a Valkey outage only logs a warning (the epoch check still fences). Each message of a run carries the idempotency key `sch-<schedule>-<due time>-<hash of zone and recipient>`, so a run repeated after a crash never duplicates a message, and a run completed twice is a no-op (`completed_epoch`).

- **Misfire policy.** After an outage a `cron` schedule runs once for the missed slots, then continues at its next slot after the later of now and its due time; it never fires a burst. A `one_off` or `recipient_tz` slot runs late. After five claims that ended `UNAVAILABLE` a run is `abandoned` (`ConcordScheduleRunsAbandoned`).
- **Sizing.** Each replica runs `CONCORD_SCHEDULER_CONCURRENCY` runs; two replicas are the floor for availability, not capacity. A run sends through the normal path, so the sending budget and every policy gate apply at run time.
- **Secret.** `CONCORD_SCHEDULER_TOKEN`: OpenBao `concord/shared/service-tokens` key `scheduler`, synced into the core's Secret `concord-core-service-tokens` and the scheduler's `concord-scheduler-token`. Create the key **before** the first deploy of the core with this change (its ExternalSecret needs it), and rotate it by changing it in OpenBao and bumping `secretsRevision` of both charts in one pull request.
- **Campaigns.** A campaign's send time is one of these schedules; its fan-out runs on the core as the schedule run. Signals `concord_core_campaign_{recipients,runs}_total`, `concord_core_campaign_{start_lag,batch}_seconds`; alerts in `deploy/observability/rules/alerts/concord-campaigns.yaml`, runbook [campaigns.md](./runbooks/campaigns.md).
- **Signals and runbook.** `concord_scheduler_{polls,claims,runs,stale_lease}_total`, `concord_scheduler_start_lag_seconds`, `concord_scheduler_runs_active`, and on the core `concord_core_schedule_{claims,runs,stale_lease}_total` and `concord_core_schedule_start_lag_seconds`; alerts in `deploy/observability/rules/alerts/concord-scheduler.yaml`, runbook [scheduler.md](./runbooks/scheduler.md).

### Workload identity

The core checks which workload calls it, on top of the Istio `AuthorizationPolicy` ([ADR-022 addendum](./adr/ADR-022-zero-trust-runtime-security.md#addendum-2026-12-12-the-core-identifies-callers-with-projected-service-account-tokens), [THREAT_MODEL.md](./THREAT_MODEL.md) T15). Ambient ztunnel hides the peer certificate, so each adapter sends its projected service account token (audience `concord-core`, 10 minutes, rotated by kubelet) in `Concord-Workload-Token`; the core verifies it offline against the cluster's signing keys and allows the call only for the workloads its procedure lists in `internal/core/workloadid/allowlist.go`.

- **Mode.** `CONCORD_WORKLOAD_IDENTITY` is `enforce` in the charts (staging and prod overlays set it explicitly) and `off` in compose and local development. The core refuses `off` when `CONCORD_ENV=prod`. Do not use `off` to silence an alert: it disables the check for every caller.
- **Signing keys.** The core reads the API server's OIDC discovery document and its `jwks_uri` path with its own service account token (projected at `/var/run/secrets/concord/kube-api` with the cluster CA). Keys are cached and refreshed when a token names an unknown `kid`, at most once every 30 seconds, so a key rotation of the cluster needs no restart. `CONCORD_WORKLOAD_ISSUER` must equal the cluster's `--service-account-issuer`. The core's NetworkPolicy allows the control plane on port 6443 (`network.nodesSubnet`).
- **Adding a caller or an RPC.** Edit the table in `allowlist.go`; for a new workload also add its service account to the core chart's `authorizationPolicy.allowedServiceAccounts` and a `workloadToken` to its chart. The tests fail until the table, the descriptors and the Istio policy agree.
- **Metrics and alerts.** `concord_workload_refusals_total{procedure, caller, reason}` (never token contents), the alerts `ConcordWorkloadCallRefused` and `ConcordWorkloadKeysUnavailable`, and the [runbook](./runbooks/workload-identity.md).
- **Service tokens stay.** `CONCORD_WORKER_TOKEN` and the other service tokens are still required; in enforce mode `DeliveryService` and `DeliveryEventService` also require the `concord-worker` identity.
- **`concordctl` from a workstation.** It runs outside the cluster (usually through `kubectl port-forward`) and has no pod token. Staff mint a short-lived token for the `concord-operator` service account the core chart creates, which the core allows only `AdminService`, `FeedbackIngestService` and `MailScanService`:

  ```sh
  kubectl -n concord create token concord-operator --audience concord-core --duration 10m > "$HOME/.concord-workload-token"
  export CONCORD_WORKLOAD_TOKEN_FILE="$HOME/.concord-workload-token"
  concordctl admin suspend --code abuse org_...
  ```

  Creating the token needs the RBAC right `create` on `serviceaccounts/token` of `concord-operator`. The core chart renders it (`deploy/charts/concord-core/templates/operator-access.yaml`): the Role `concord-operator-token-minter` allows `create` on `serviceaccounts/token` for `resourceNames: [concord-operator]` in the release namespace and nothing else, and a RoleBinding gives it to the group `operatorAccess.staffGroup` (default `concord-staff`; set it per environment in `deploy/gitops/envs/<env>/concord-core.values.yaml` to the group name your OIDC identity provider puts in the `groups` claim the API server reads). Do not bind it to anyone else. The token expires on its own; the staff service token (`CONCORD_ADMIN_TOKEN`) is still needed for the call itself.

## 3. Backup, restore & disaster recovery

One Hetzner network zone (`eu-central`) across its three locations, with an encrypted copy of all durable data at a second provider ([ADR-025](./adr/ADR-025-backup-disaster-recovery-and-region-strategy.md)).

| System | What is protected | Method | RPO | RTO | Restore test |
| :--- | :--- | :--- | :--- | :--- | :--- |
| PostgreSQL (tenant DB, Stalwart DB) | Everything | CloudNativePG: synchronous standby in another zone + continuous WAL archive and daily base backup to off-site object storage | 0 in-region; ≤ 5 min off-site | < 10 s failover; < 30 min PITR | Weekly automated PITR into a scratch cluster, with row-count and checksum assertions |
| PostgreSQL, Stalwart (`stalwart-db`, its own CloudNativePG cluster) | Mailbox metadata, full-text index, lookups | Same method, through the Barman Cloud plugin to the bucket `<cluster>-stalwart-db` (`deploy/infra`), kept 35 days; configured in `deploy/gitops/platform/stalwart-db.values.yaml`. Alerts `StalwartDatabaseBackupStale`, `StalwartDatabaseWALArchiveBacklog` | 0 in-region; ≈ 5 min off-site | < 10 s failover; < 30 min PITR | Manual drill (below) until the weekly PITR job exists for every database |
| SeaweedFS (raw mail, attachments; `CONCORD_BLOB_DRIVER=s3`) | All blobs (client-side encrypted; useless without the KEKs, which are backed up with OpenBao) | Replication `010` across zones + continuous async replication to the off-site bucket (versioned, object-lock 30 days) | ≤ 15 min off-site | < 1 h to serve from off-site | Monthly: restore a random sample of 1,000 objects and verify SHA-256 |
| SeaweedFS, Stalwart blobs (bucket `stalwart-blobs`) | Message content of mailboxes | A CronJob copies new objects every 15 minutes to `<cluster>-blobs/stalwart-blobs/` (versioned, 30-day object lock; the job never deletes there), `deploy/charts/stalwart` `blobBackup`. Alerts `StalwartBlobBackupStale`, `StalwartBlobBackupJobFailing` | ≤ 15 min off-site | < 1 h to serve from off-site | Weekly CronJob: every object older than an hour exists off-site, and a random sample of 1,000 is downloaded from the copy and compared byte for byte (`StalwartBlobRestoreTestStale` after 30 days) |
| NATS JetStream | In-flight messages | R=3 file storage across zones; not backed up off-site (messages are transient; the outbox and the ledger allow replay) | 0 in-region | < 1 min leader election | Nightly chaos test |
| Valkey | Rate-limit and idempotency state | Replica + AOF `everysec`; not backed up off-site (rebuildable; see idempotency rule in [PLAN.md §3](../PLAN.md#schema-rules-that-apply-to-every-table)) | ≤ 1 s | < 3 s failover | Nightly chaos test |
| Meilisearch | Search index | Not backed up; rebuilt from Stalwart by `concord-inbox reindex` ([runbook](./runbooks/search.md#rebuild-the-index)) | n/a | Search degraded until reindex (≈ 1 h per 10M messages); mail unaffected | Monthly reindex in staging |
| KumoMTA spool | Queued outbound mail | Local NVMe; a lost node loses its queued mail, which the worker re-injects from the ledger for any message without a final event after 15 min | ≤ 15 min delay | Automatic | Nightly chaos test |
| OpenBao | Secrets, Transit keys | Raft snapshots every hour to off-site storage, encrypted with an age key held offline; auto-unseal via the seal OpenBao (Transit), whose own unseal shares are held by 3 of 5 people | ≤ 1 h | < 30 min | Quarterly restore into a scratch cluster |
| KEKs (OpenBao Transit) | Root of all envelope encryption | Part of the OpenBao raft snapshots above; key deletion disabled (`deletion_allowed=false`); a standby OpenBao in the DR region restores the latest snapshot daily | ≤ 1 h | < 30 min | Quarterly decrypt test from the DR region |
| Cluster state | Everything else | Git (Argo CD, OpenTofu, DNSControl); OpenTofu state in a versioned bucket | 0 | Region rebuild < 4 h | Twice-yearly full rebuild drill |
| Observability data | Metrics, logs, traces | Not backed up; replicated in-region (VictoriaMetrics replication factor 2, Loki and Tempo 3 on SeaweedFS); 30 d logs, 13 months metrics, 14 d traces | n/a | n/a | — |

Rules:

- A backup that has not been restored by an automated job in the last 30 days counts as missing. `concord_backup_last_verified_seconds` is alerted on (P2).
- Backups are encrypted with a key that the production cluster can write with but not read with (separate restore role).
- GDPR erasure reaches backups by expiry: backups older than 35 days are deleted, so erased data is gone from every copy within 35 days ([COMPLIANCE.md §2](./COMPLIANCE.md#2-data-subject-rights)).
- **Region loss** (all of `eu-central`, or the Hetzner account): MX records carry a secondary MX at the second provider that accepts and queues mail (store-and-forward only) so inbound mail is deferred, not bounced, while the primary region is rebuilt. Sending resumes once the rebuild completes; SMTP and API clients receive retryable errors in the meantime.

### Restore drill

The drill proves a restore from the off-site copies, not from the live system, and is run in staging at least every 30 days (a backup not restored in 30 days counts as missing). Each system has its procedure in a runbook; the drill runs them against a scratch target and records the result in `drills/YYYY-MM-DD-<name>.md`.

| Part | Procedure | Pass condition |
| :--- | :--- | :--- |
| Tenant PostgreSQL | [postgres-failover.md](./runbooks/postgres-failover.md), point-in-time restore into a scratch cluster | Row counts and checksums match at the restore point |
| Stalwart PostgreSQL | [stalwart-mx.md](./runbooks/stalwart-mx.md#restore) steps 1 to 2 into a scratch `stalwart-db` cluster of another name | The database opens; principals, mailboxes and message index counts match the source at the restore point |
| Stalwart blobs | The `stalwart-blob-restore-test` CronJob (weekly, automatic), plus [stalwart-mx.md](./runbooks/stalwart-mx.md#restore) step 3 into a scratch bucket | The job finishes with no differences; a sampled message of the restored database opens from the restored bucket |
| Together | Point a scratch Stalwart at the restored database and bucket, then run `concord-inbox reindex` for one test organization | A test mailbox lists its messages and a message body is readable; search finds it after the reindex |
| Platform | [region-loss.md](./runbooks/region-loss.md) (twice a year, whole region) | Within the RTO |

Automated today: the blob copy and its weekly restore test, and the age alerts of both backups. Not automated yet: the scratch-cluster restores of either PostgreSQL (the `concord_backup_last_verified_seconds` signal of the rules above does not exist; no alert covers the 30-day limit for a database restore), and the combined restore. [PLAN.md](../PLAN.md) keeps those open.

### Stalwart secrets

All under OpenBao `concord/shared/stalwart` (read by external-secrets into `concord-mail`, and for the database owner into `concord-data`): `db_user`, `db_password`, `admin_secret`, `hook_secret`, `s3_access_key`, `s3_secret_key` (the `stalwart` identity of SeaweedFS, limited to `stalwart-blobs`, defined in `concord/data/seaweedfs` `s3_config`), `s3_backup_access_key`, `s3_backup_secret_key` (a read-only identity for the blob copy; only when `blobBackup` is on), `metrics_secret` (also read by the scraper) and `arc_private_key` ([ARC key](./runbooks/stalwart-mx.md#arc-key)). Off-site credentials: `concord/data/stalwart-backup` `access_key_id`, `secret_access_key`, a key that can write and read but not delete. The relay's client certificate needs no secret: cert-manager issues it from the internal CA (`stalwart-relay-client-tls`). Rotation: change the value in OpenBao, then bump `externalSecrets.secretsRevision` in `deploy/gitops/envs/<env>/stalwart.values.yaml` and roll one node at a time; `db_password` must also be set in the database (the owner secret `stalwart-db-credentials` follows OpenBao, CloudNativePG applies it).

### Object storage buckets of concord-inbox

Both buckets are declared in `createBuckets` of `deploy/gitops/platform/seaweedfs.values.yaml` (never created by hand), each with a TTL: `concord-inbound` (inbound route attachments, `inbound/<org_id>/<sha256>`) 7 days, and `concord-mailbox-exports` (`exports/<org_id>/<request>.mbox`) 3 days. Attachment URLs last 15 minutes and are issued once, while the hook answers the sending server; a retried message stores the object again, which restarts its TTL. Exports are deleted by the lifecycle loop when their 24-hour link expires, so the TTL only catches a file the loop missed. The organization purge still deletes both prefixes at once. Production runs SeaweedFS in-cluster for these (the Hetzner buckets of `deploy/infra` hold backups only), so there is no Terraform bucket for them. The identity `concord-inbox` (`Read`, `Write`, `List` on these two buckets only) belongs in `s3_config` of OpenBao `concord/data/seaweedfs`, its keys in `concord/inbox/s3`; the chart does not read them yet, because `CONCORD_INBOX_ATTACHMENTS` and `CONCORD_INBOX_EXPORTS` are off until a customer-reachable S3 endpoint exists. `scripts/check-bucket-declarations.sh` fails a bucket a chart or the core names that `createBuckets` does not declare, or a declared bucket without a `ttl` or a "No TTL:" reason.

### Key encryption keys (OpenBao Transit)

`CONCORD_KEYS_DRIVER=transit` keeps the key encryption key inside OpenBao ([ADR-011](./adr/ADR-011-email-security-protocols-and-content-defense.md), [ADR-022](./adr/ADR-022-zero-trust-runtime-security.md)). `local` and `memory` are refused when `CONCORD_ENV=prod`; development, compose and CI stay on `local`.

- **How it seals:** every `Encrypt` draws a fresh 256-bit data key in the core, seals the plaintext with AES-256-GCM under it, and asks Transit to wrap the data key (`POST /v1/<mount>/encrypt/<key>`). Only data keys go to OpenBao, never payloads. `Decrypt` sends the wrapped data key to `.../decrypt/<key>` and opens the payload locally. The Transit key is not a derived key: the binding to the owner (organization and resource) is the associated data of the local AES-GCM seal, as in the `local` driver.
- **Envelope (format 2):** `format(1) || wrappedLen(2) || wrapped || nonce(12) || sealed`. `wrapped` is Transit's ciphertext string with its key version, `vault:v3:...`. The header is part of the associated data, so a wrapped key cannot be swapped between ciphertexts. Format 1 is the `local` layout.
- **Rotation:** rotate the key in OpenBao (the module rotates it every 90 days; `bao write -f transit/keys/concord-kek/rotate` is the manual form, but change it through Git). New ciphertexts use the latest version; the version in each wrapped key keeps old ones opening. Never delete or lower `min_decryption_version` of a version that stored ciphertexts still use. A Transit `rewrap` job (re-wrapping stored wrapped keys to the latest version without touching payloads) is not built; the core's policy does not allow `rewrap`.
- **Authentication:** Kubernetes auth. The chart projects a service account token for the `openbao` audience (volume `openbao-token`, `CONCORD_KEYS_TRANSIT_JWT_PATH`); the driver logs in at `auth/<CONCORD_KEYS_TRANSIT_AUTH_MOUNT>/login` with role `CONCORD_KEYS_TRANSIT_AUTH_ROLE`, keeps the token in memory, and logs in again after two thirds of its lease and when OpenBao answers 403 once. `CONCORD_KEYS_TRANSIT_TOKEN` (a static token) exists for development and tests and is refused in prod. TLS is verified against the system roots plus the internal CA (`trustInternalCA`, optionally `CONCORD_KEYS_TRANSIT_CA_FILE`); `https` is required in prod.
- **As code:** `deploy/infra/modules/openbao-transit` creates the `transit` mount, the key `concord-kek` (`aes256-gcm96`, not exportable, `deletion_allowed=false`), the policy `concord-core-keys` (update on `transit/encrypt/concord-kek` and `transit/decrypt/concord-kek` only) and the role `concord-core` of the `kubernetes` auth mount (service account `concord-core`, namespace `concord`, audience `openbao`, one-hour tokens). It is applied from the day-0 module against each environment's OpenBao; nothing is configured by hand. The Kubernetes auth method itself belongs to the OpenBao platform install.
- **Retries and timeouts:** one attempt is bounded by `CONCORD_KEYS_TRANSIT_TIMEOUT` (5 s); network errors and 5xx answers are retried up to `CONCORD_KEYS_TRANSIT_MAX_ATTEMPTS` (3) with exponential backoff and jitter. 4xx answers are never retried. A failure surfaces as `UNAVAILABLE` (retryable); a `decrypt` 400 surfaces as an invalid ciphertext.
- **Data key cache: none.** Each `Decrypt` is one Transit call. The call volume is one per secret opened (DKIM key per signed message, provider token per DNS call, webhook and TOTP secrets) and one per message body object opened (the blob store seals each object under its own data key, wrapped by the key manager once, then streams the chunks locally). A message read is therefore one extra round trip of a few milliseconds inside the cluster, and Transit's work per call is one AES-GCM operation on 32 bytes. Before launch, measure the send and read paths with the k6 load tests against a real OpenBao; if OpenBao's active node becomes the limit, add a bounded cache (a few thousand entries, TTL under a minute, never logged, never written) keyed by the wrapped key. Until then, OpenBao availability is part of the send path: see [keys-transit.md](./runbooks/keys-transit.md).
- **Signals:** `concord_keys_transit_request_duration_seconds{operation,outcome}`; `operation` is `login`, `encrypt` or `decrypt`, `outcome` is `ok`, `client_error`, `server_error`, `network_error` or `invalid_response`. No key, token, organization or message label exists. Alerts `ConcordKeysTransitUnavailable` (P1) and `ConcordKeysTransitRejected` (P2).
- **Migrating from `local` (read old, write new):** switch `CONCORD_KEYS_DRIVER` to `transit` and keep `CONCORD_KEYS_LOCAL_KEKS` set. The transit driver then holds that keyring read-only: ciphertexts of format 1 open with it (they never call OpenBao), and every new ciphertext is format 2. Nothing is rewritten on the switch. Old ciphertexts disappear as their owners are rewritten: message bodies when they are purged (at most the 90-day retention plus the backup retention), DKIM keys when they rotate (`CONCORD_DKIM_ROTATION`), and provider tokens, webhook secrets and TOTP secrets when a customer replaces them; there is no bulk re-encryption job yet. Remove `CONCORD_KEYS_LOCAL_KEKS` (and the `keks` property of the `concord-core-keys` ExternalSecret) only when no format 1 ciphertext remains, including in backups you may restore. Until then the legacy KEKs are as sensitive as before: keep them in OpenBao KV, not in Git.

### Object storage (message content)

With `CONCORD_BLOB_DRIVER=s3` the Mail Core keeps raw message content in an S3-compatible bucket (SeaweedFS in-cluster, or AWS S3, R2, MinIO; [ADR-005](./adr/ADR-005-attachment-storage-seaweedfs-and-clamav.md)). Each object is `<org_id>/<sha256(key)[0:2]>/<sha256(key)>` and is encrypted before upload with a per-object data key wrapped by `CONCORD_KEYS_DRIVER` and bound to the organization and key (ADR-011). The bucket therefore holds no readable content and no addresses or subjects.

In `deploy/gitops` every environment runs this way: the core talks to the SeaweedFS filers' S3 port over HTTPS (`https://seaweedfs-filer.concord-data.svc:8443`, certificate `seaweedfs-s3-tls` from the concord-internal CA), bucket `concord-blobs` (created by the SeaweedFS chart with a 100-day TTL as the lifecycle backstop), identity `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY` from OpenBao `concord/core/s3`. SeaweedFS reads its identities JSON from OpenBao `concord/data/seaweedfs` (`s3_config`); the core's identity there must be limited to `concord-blobs`.

- **Bucket setup** (as code, never by hand): a dedicated, private bucket with versioning **off** in the primary (the core never overwrites; versions would keep purged bodies), no public access, TLS only (`aws:SecureTransport` deny on AWS). SeaweedFS: create it with `s3.bucket.create -name <bucket>` from the deployment job and give the core an identity limited to that bucket (`Read`, `Write`, `List`). The local stack does this in the `seaweedfs-bucket` job.
- **Permissions:** the core needs `GetObject`, `PutObject`, `DeleteObject` and `ListBucket` on the bucket only. `ListBucket` matters: without it S3 answers `403` instead of `404` for a missing object, which the core reports as a configuration error rather than "not found".
- **Lifecycle backstop:** the body purge job ([§6](#message-body-purge)) deletes bodies when their retention ends. As a backstop, the bucket expires every object 100 days after creation (above the 90-day ceiling of [COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule), so it never races the job). On SeaweedFS this is the `ttl: 100d` of `createBuckets` in `deploy/gitops/platform/seaweedfs.values.yaml`; on another S3 service declare the equivalent rule in `deploy/infra` (`modules/object-storage`, `expire_days`). An object the backstop removes before the job reaches it is reported as already deleted, which the job accepts.
- **Credentials:** static keys come from a Secret (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, External Secrets); on AWS prefer IRSA (`eks.amazonaws.com/role-arn` on the core's ServiceAccount, no keys at all). Rotate static keys by creating a second key for the identity, updating the Secret, rolling the core, then deleting the old key; both work in between, so no request fails.
- **Key rotation:** rotating the KEK (OpenBao Transit rotation, or `CONCORD_KEYS_LOCAL_KEKS` with the new key first in development) needs no object rewrite: new objects use the new KEK, old objects keep opening as long as the old KEK stays in the keyring. Keep old KEKs at least as long as the longest body retention (90 days) plus the backup retention. Losing a KEK makes every object wrapped by it unreadable (`concord_blob_operation_errors_total{kind="corrupt"}`).
- **Backups:** replicate the bucket to the off-site bucket of [§3](#3-backup-restore--disaster-recovery) (versioned, object-lock 30 days; the off-site copy may version, since it expires by lock and lifecycle). Restore is a copy back into the primary bucket; objects open only with the matching KEKs, so restore OpenBao first.
- **Signals:** `concord_blob_operation_duration_seconds{driver="s3",op,result}` and `concord_blob_operation_errors_total{driver="s3",op,kind}` (`unavailable`: the store is down or throttling, sends are refused as retryable; `corrupt`: an object failed authentication, investigate tampering or a lost KEK; `error`: configuration, for example a 403). `/readyz` reports `"blobs":"degraded"` when the bucket cannot be reached; it is advisory, so the core stays in service for everything that does not need content.

### KumoMTA delivery pipeline

The core injects into KumoMTA over HTTPS; KumoMTA's log hook posts results to concord-worker, which relays them to the core ([DELIVERABILITY.md §4.5](./DELIVERABILITY.md#45-delivery-through-kumomta-and-asynchronous-results)). Configuration is `deploy/kumomta/` plus environment secrets.

| Secret | Held by | Rotation |
| :--- | :--- | :--- |
| Injection token (`CONCORD_KUMOMTA_TOKEN` = `KUMO_INJECT_TOKEN`) | concord-core, KumoMTA | Change both together: injections refused in between are deferred and the outbox retries them |
| Hook secret (`CONCORD_KUMO_HOOK_SECRET` = `KUMO_HOOK_SECRET`) | KumoMTA, concord-worker | Set the new value as `CONCORD_KUMO_HOOK_SECRET` and the old one as `CONCORD_KUMO_HOOK_SECRET_PREVIOUS` on the worker, then change `KUMO_HOOK_SECRET`, then remove the previous value. A mismatch is still not fatal: the hook retries 401, 403 and 404 replies (as well as 429 and 5xx) for 3 days and drops only 400, 413 and 415, so a mismatch or a worker without the endpoint delays results but loses none |
| Worker token (`CONCORD_WORKER_TOKEN`) | concord-core, concord-worker | The one token of both service-only RPCs (`DeliveryService` and `DeliveryEventService`): change it on both together with a rolling restart of core and worker. In between, the hook's relay gets 401 so the worker answers 503 and KumoMTA retries, and queued deliveries are redelivered with backoff ([Delivery queue](#delivery-queue)) |
| VERP keyring (`CONCORD_VERP_SECRETS`) | concord-core | Prepend the new secret; remove the old one no earlier than 3 days later (KumoMTA's maximum queue age), or late bounces are rejected as unattributable |

Signals:

- `concord_delivery_results_total{kind,outcome}`: `rejected` above zero means records that no VERP token explains (a wrong keyring, or forged reports reaching the hook); `duplicate` is normal after retries.
- `concord_bounces_total{class,kind}`: a rise of `block` is a reputation problem at an ISP (check the pool's IPs and Postmaster data), a rise of `hard` is list quality (breaker territory).
- KumoMTA's own queue metrics and the `concord.log_hook` queue: a growing hook queue means concord-worker or the core is down; results are delayed, not lost, for up to 3 days.
- `kumomta-queue.md` is the runbook for queue growth, ISP deferrals and spool disk.

Limits today: delivery results are only as durable as KumoMTA's hook queue (3 days). A recipient's status never moves back to an earlier stage (queued or deferred, then sent, then delivered, bounced or complained), so a KumoMTA deferral stays in the timeline but leaves the recipient `sent`, and an outbox retry for another recipient does not inject it again.

### Rolling KumoMTA

KumoMTA (`deploy/charts/kumomta`) updates with `OnDelete`: a new image or policy never restarts a pod by itself, and a rollout is one node at a time. What exists today:

- **What makes a restart safe:** the spool is RocksDB on the node's local volume, which follows the node, so a restarted pod finds its queue again; on `SIGTERM` KumoMTA stops accepting injections (the core's outbox retries them and the Service sends them to the other pod) and the pod gets 120 s to finish its deliveries. The PodDisruptionBudget keeps one pod up during node drains.
- **Procedure (manual, interim):** (1) `kcli queue-summary` against the pod and wait until the ready queues are small, or accept that the rest is delivered after the restart; (2) delete the pod of one node and wait for it to be `Ready` (the pod comes back on the same node: the volume pins it); (3) send a test message through `concordctl` or the staging seed test, and only then take the next node. A change to `kumomta-egress.values.yaml`, `init.lua` or `shaping.toml` rolls the same way: the ConfigMap checksum marks the revision, and a pod keeps the old policy until it is deleted.
- **Gap:** `concordctl ops roll kumomta --node <n>`, referred to by [DEPLOYMENT.md §6](./DEPLOYMENT.md#6-progressive-delivery) and [kumomta-queue.md](./runbooks/kumomta-queue.md), is not implemented, so steps (1) to (3) are not automated: nothing suspends a node's ready queue first, waits for it to flush, or checks a test delivery before the next node. The pod's probes are TCP checks of the TLS listener (`/api/check-liveness/v1` was not checked against the pinned image's authentication), so readiness does not say "draining" either. Tracked in PLAN.md (Phase 2).
- **Egress sources are per node.** A Floating IP is configured on one mail node, so each pod loads only its node's file (`egress-<node>.toml`, generated by `TestKumoMTAEgressFilesMatchInventory` from the inventory and the round-robin assignment of `deploy/infra/modules/mail`), and a pod without one refuses to start. The files are keyed by the Kubernetes node name (`<cluster>-<node key>`, e.g. `concord-prod-mx1`), the value of `spec.nodeName`, not by the inventory's node key; `TestKumoMTAEgressKeysAreKubernetesNodeNames` checks it. Known limit: pools are defined only on the nodes holding their addresses (in prod `mkt` and `probation` are on one node each), so an injection that the Service routes to the other node for a pool it lacks stays queued and never delivers; routing an injection to the node of its pool (per-node Services and a pool-to-node choice in the core, a KumoProxy, or every pool on every node) is not built. **For this reason, and because no local-disk StorageClass is provisioned, KumoMTA is switched off in staging and prod (`enabled.kumomta: false`); enable it only when both preconditions hold.** The chart is still rendered and validated for every environment by `scripts/helm-lint.sh`. Weights follow the inventory's warmup stage, regenerated through a pull request; the per-source warmup shaping (`concord-core egress render -file shaping`) is not shipped, because the core enforces the daily caps in its policy and a static file would throttle a warming IP after its stage advances.
- **Resolver and logs:** MX and TLSA lookups go through Unbound with DNSSEC validation. Local log segments are off in the cluster (`KUMO_LOCAL_LOGS=false`: they have no retention and would fill the volume); delivery results go to the log hook, and KumoMTA's own metrics are not scraped yet.

### Authoritative DNS verification

Staging and prod set `CONCORD_DNS_VERIFY_MODE=authoritative` ([DNS.md](./DNS.md#authoritative-verification-as-built)): the core asks each customer zone's own nameservers, so a fix shows at once and a stale nameserver is found. Operating notes:

- **Roll back** by setting `CONCORD_DNS_VERIFY_MODE: recursive` in `deploy/gitops/envs/<env>/concord-core.values.yaml` and merging it; verification then uses Unbound again. Nothing else changes.
- **What to watch** (no alert: both outcomes are usually the customer's nameservers, not ours): `concord_dns_authoritative_queries_total{outcome}` (`timeout`, `bad_response`, `blocked`), `concord_dns_authoritative_all_failed_total` and `concord_dns_authoritative_inconsistent_total`. A rise in `all_failed` or `timeout` across many customers at once points at our egress: check that the core's pods can reach UDP and TCP 53 on the internet (network policy, NAT, the node's firewall) before blaming nameservers. Domain-level fallout shows in the existing `ConcordDomainsDegradingInBulk` alert and the unresolved-checks SLO.
- **A customer says "I fixed it but Concord disagrees":** the check names the nameservers that differ. Ask them to compare `dig @<server> <name>` for each; the usual cause is a secondary that has not transferred the zone or an old nameserver still delegated at the registrar.
- **Limits** (query budget, timeouts, hops, nameservers) are constants of the driver; `concord_dns_authoritative_limit_total{limit}` counts hits. A steady `query_budget` count means zones with many nameservers or long CNAME chains.

### Edge: one-click unsubscribe and MTA-STS

The edge role of concord-api (`edge.enabled` in its chart, the `concord-api-edge` Deployment; [API.md §10](./API.md#10-public-edge-endpoints)) is the only public, unauthenticated surface. It holds no database credentials and reaches only the Mail Core's `EdgeService` and Valkey (its NetworkPolicy allows ingress from Traefik only and egress to the core pods, Valkey and DNS only; the core's Istio AuthorizationPolicy admits its ServiceAccount).

| Secret | Held by | Rotation |
| :--- | :--- | :--- |
| Edge Valkey URL (`CONCORD_VALKEY_URL`, Secret `concord-edge-valkey`) | the edge | Change the Valkey password with a second ACL user or `requirepass` switch, update it in OpenBao, bump the edge's `secretsRevision` to roll it. While a replica cannot authenticate it limits per replica (counted in `concord_edge_ratelimit_fallback_total`) and keeps serving |
| Inbox hook secret (`CONCORD_INBOX_HOOK_SECRET`) | Stalwart, concord-inbox | OpenBao `concord/shared/stalwart` key `hook_secret`. Put the new value in OpenBao and the old one in `CONCORD_INBOX_HOOK_SECRET_PREVIOUS` on the hook, bump `secretsRevision`, then roll Stalwart onto the new value, then remove the previous one. A mismatch tempfails inbound mail (`451`) and senders retry, so none is lost |
| Stalwart administrator (`CONCORD_STALWART_SECRET`) | Stalwart, concord-inbox-reconciler | OpenBao `concord/shared/stalwart` key `admin_secret`. Change it, then bump `secretsRevision` in `concord-inbox.values.yaml` (it rolls both workloads) together with Stalwart's. Until both run on the new value the reconciler reports `auth` errors and changes wait; mail flow is unaffected |
| Webmail master secret (`CONCORD_WEBMAIL_MASTER_SECRET`) | Stalwart, concord-api | OpenBao `concord/shared/stalwart` key `webmail_master_secret`: the secret of a Stalwart master user made for the webmail JMAP proxy alone (`CONCORD_WEBMAIL_MASTER_USER`), apart from `concord-inbox`'s. It can open any mailbox, so only the proxy holds it. Add the new user or secret in Stalwart, update OpenBao, bump `secretsRevision` in `concord-api.values.yaml`, then remove the old one. Until both run on it the proxy answers `502` and users see webmail fail; mail flow is unaffected ([webmail-proxy.md](./runbooks/webmail-proxy.md)) |
| Edge token (`CONCORD_EDGE_TOKEN`) | concord-core, the edge | OpenBao `concord/shared/service-tokens` key `edge`, synced into the core's and the edge's Secrets by ESO. Change it there, then bump `secretsRevision` in both charts' environment values in one pull request. In between the edge answers `503` (never `404`), and mailbox providers retry a one-click POST later |
| Scheduler token (`CONCORD_SCHEDULER_TOKEN`) | concord-core, concord-scheduler | OpenBao `concord/shared/service-tokens` key `scheduler`, synced into both Secrets by ESO. Change it there, then bump `secretsRevision` in both charts' environment values in one pull request. In between the scheduler's claims fail (`UNAUTHENTICATED`) and scheduled sends wait; nothing is lost, the next claim after the roll runs what is due (a cron schedule once) |
| Unsubscribe keyring (`CONCORD_UNSUBSCRIBE_SECRETS`) | concord-core | Prepend the new secret and roll the core; new mail is sealed with it and every listed secret still opens old links. Keep an old secret for as long as its mail may be read: at least the marketing body retention (90 days), better a year. Removing it turns its links into `404`; a recipient can still use their mail client's unsubscribe only if the client fetches it again |

| Tracking keyring (`CONCORD_TRACKING_SECRETS`) | concord-core | Opt-in (together with `CONCORD_DNS_TRACKING_HOST`). OpenBao `concord/core/keyrings` key `tracking`, comma-separated secrets of at least 32 bytes, newest first. Prepend the new secret and roll the core; new mail is sealed with it and every listed secret still opens old links. Keep an old secret for the token lifetime (`CONCORD_TRACKING_TOKEN_TTL`, default 365 days) or its click links become `404` and its opens stop being recorded. Removing a secret is also how every click link sealed with it is revoked |

The two unsubscribe variables and `CONCORD_UNSUBSCRIBE_BASE_URL` on the edge must name the same host. Both come from `hosts.unsubscribe` in `deploy/gitops/envs/<env>/apps.yaml`, and `scripts/helm-lint.sh` fails when the rendered values differ. Changing the base URL affects only new mail: keep the old host routed to the edge until its mail is no longer read.

#### Edge certificates

**Customer hosts (automatic).** With `CONCORD_EDGE_CERTIFICATES=true` on the core and `edge.customerTLS.enabled` on the edge, the edge obtains, renews and serves the certificate of every verified customer host (`mta-sts.`, `links.`, `autoconfig.` and `autodiscover.<domain>`) itself, with ACME HTTP-01. Nobody edits `edge.hosts.*` for a customer domain. The flow ([ADR-022 addendum](./adr/ADR-022-zero-trust-runtime-security.md#addendum-2026-12-12-per-domain-certificates-the-edge-obtains-them-the-core-decides)):

1. The customer publishes the CNAME and the core's DNS check verifies it (customer verify or the reconciler). The core records the host as wanted (`domain_certificates`).
2. Traefik passes TLS for those host names through to the edge (`IngressRouteTCP`, PROXY protocol v2), and routes `/.well-known/acme-challenge/` of those hosts on port 80 to the edge. The first handshake or the edge's reconcile loop (every minute) asks the core `AuthorizeCertificate`; only an exact, verified, enabled host of an active organization is allowed (otherwise the edge neither orders nor serves).
3. The edge orders, answers HTTP-01 statelessly (the key authorization is derived from the one ACME account key, so any replica answers any order), and sends the chain and key to the core, which seals the key with the key manager and stores it. Replicas serve from an in-memory cache and refresh from the core every 10 minutes.
4. Renewal starts 30 days before expiry. Failures back off from 5 minutes up to 24 hours (an ACME rate limit at least an hour). The core also caps itself at 40 certificates per week per registered domain and 150 orders per 3 hours per account, below the CA's limits.
5. When the `links.` certificate is issued the core sets `tracking_certificate_ready`; removal clears it.

Settings and wiring (all in Git): the chart's `edge.customerTLS` (TLS port 8443, `CONCORD_TLS_ADDR`, `CONCORD_TLS_PROXY_PROTOCOL`, `CONCORD_ACME_DIRECTORY_URL`, `CONCORD_ACME_EMAIL`), the ACME account key (`CONCORD_ACME_ACCOUNT_KEY`, PEM, from the OpenBao path `concord/edge/acme-account`, property `key`, by ExternalSecrets; generate it once with `openssl ecparam -genkey -name prime256v1 | openssl pkcs8 -topk8 -nocrypt` and write it to OpenBao, never to Git), the egress rule to the ACME server (`acmeEgress`), and `platformHosts` (the platform's own `links.`/`mta-sts.` hosts, which stay on cert-manager). The edge refuses to start with a partial setting, and in production with a non-https ACME directory. Traefik v3 rule syntax is required (`!` in `HostSNIRegexp` rules).

**Override and removal.**

- The admin flag `concordctl admin domain tracking-certificate` stays, as an override only when automation is off (`CONCORD_EDGE_CERTIFICATES` unset): then staff install the certificate by hand and mark it ready, as before, and `edge.hosts.tracking` holds the host. With automation on, the RPC refuses (`INVALID_ARGUMENT`): the core owns the flag. Removing the RPC and the CLI command is a later contract step, after every platform runs automation.
- A host is removed when its domain or organization is deleted (the table cascades), when the domain is suspended, paused-and-unverified or its CNAME check stops verifying (`Sync` runs after every DNS check write, in customer verify and in the reconciler), and when the edge asks again and the core refuses (the edge's decision cache is 5 minutes for allowed and 1 minute for refused hosts). **Gap:** a host nobody asks about again, on a domain the reconciler no longer visits (suspended or paused), is cleaned only at the next reconcile of that domain, which can be later, or not at all until the domain is resumed. Serving stops sooner than storage: a handshake always asks the core first (cached at most 5 minutes), so a refused host is no longer served within that time, but the stored row and its sealed key stay until the next `Sync`, `AuthorizeCertificate` or work-list pass of that host.

**Manual path (platform hosts, or automation off).** cert-manager issues one Certificate per edge host (`edge.ingress.certificate.enabled`; HTTP-01 through the edge Ingress, `renewBefore` 30 days, a fresh ECDSA key each time):

1. The unsubscribe host is `hosts.unsubscribe` in `deploy/gitops/envs/<env>/apps.yaml`, issued once per environment.
2. The platform's own `mta-sts.<zone>`, `autoconfig.<zone>` and `links.<zone>` hosts go in `edge.hosts.mtaSTS`, `clientConfig` and `tracking` and in `customerTLS.platformHosts`.
3. With automation off, a customer domain is added to `edge.hosts.*` by pull request after checking its CNAME (`concordctl deliverability audit-dns --zone <domain>`), and for tracking the staff flag is set after issuance and cleared when the customer turns tracking off for good.
4. A failed issuance or renewal alerts through [cert-expiry.md](./runbooks/cert-expiry.md) (cert-manager) or [edge-certificates.md](./runbooks/edge-certificates.md) (the edge).

Until a host's certificate is issued, mail clients fall back to asking for the servers, and senders cannot fetch that domain's policy. RFC 8461 treats that as no policy (mail is still delivered), so a missing certificate never blocks a customer's inbound mail.

**Edge certificate signals** (no host or domain labels): `concord_edge_certificate_orders_total{kind,outcome,reason}`, `concord_edge_acme_rate_limited_total`, `concord_edge_certificate_handshakes_total{result}`, `concord_edge_certificates_expiring_soon` (within 14 days), and in the core `concord_certificate_decisions_total{result,refusal}` and `concord_certificate_orders_total{outcome,failure}`. Alerts: `ConcordEdgeCertificateExpiringSoon`, `ConcordEdgeCertificateOrdersFailing`, `ConcordEdgeAcmeRateLimited`, `ConcordEdgeHandshakeErrors`; runbook [edge-certificates.md](./runbooks/edge-certificates.md).

Signals:

- `concord_unsubscribe_requests_total{operation,outcome}` (`check` or `unsubscribe`; `valid`, `recorded`, `already`, `unknown`, `error`): a burst of `unknown` is someone guessing tokens (they are rate limited per address and cannot be forged); `error` above zero means the core's store failed and the edge answered `503`.
- The edge's access log has the route pattern, status and request ID of each request, never the token or the address.
- `concord_edge_ratelimit_fallback_total{reason}` above zero means Valkey failed and replicas are limiting on their own (a client may then get up to one limit per replica). `/readyz` shows `"ratelimit":"degraded"` (advisory). Restore Valkey; nothing else is needed.
- Audit: each recorded unsubscribe writes `suppression.unsubscribe` (actor `concord-edge`) in the organization's audit log.
- MTA-STS lookups run `concord_domain_by_name` (migration `00016`), a `SECURITY DEFINER` function owned by `concord_platform` that returns at most one domain by its exact name and is callable only by `concord_app`. A lookup inside a tenant transaction sees only that tenant's domains.

### SMTP submission behind the load balancer

`concord-smtp` takes client addresses from the PROXY protocol header of the Hetzner Load Balancer, and only from `CONCORD_SMTP_PROXY_TRUSTED_CIDRS` ([SMTP.md §8](./SMTP.md#8-client-addresses-behind-the-load-balancer-proxy-protocol)). Per-IP caps, the AUTH lockout and abuse signals depend on it.

- **Turning it on or off** is one pull request that changes both the balancer's `proxyprotocol` setting in `deploy/infra` and the variable in `deploy/gitops`. Apply the balancer change and the rollout close together: in between, connections either lack a header (closed, `result="missing"`) or start with a `PROXY` line the server does not expect (`500`). To roll back, revert the pull request.
- **Signals:** `concord_smtp_proxy_headers_total{result}`. Alert when `missing`, `invalid` or `timeout` grows while `proxied` does not: the balancer stopped sending headers or the trusted range is wrong. `overload` means more than `CONCORD_SMTP_MAX_CONNECTIONS` headers were pending at once. A sudden rise of `concord_smtp_connections_rejected_total` together with a single hot client address in abuse reports suggests the trusted range is too wide or empty (every client looks like the balancer).
- **Changing the balancer's network** (new private subnet or address) needs the new range in the variable before traffic moves; keep both ranges until the move is done.

### Sending reputation and IP warmup

Circuit breakers, the volume anomaly hold and IP warmup ([DELIVERABILITY.md §4.2 and §4.7](./DELIVERABILITY.md#47-circuit-breakers-and-the-volume-anomaly-detector)) run in every Mail Core replica; their state is in Valkey (`rep:` keys, through the rate limiter's connection) and the platform table `egress_ips`. Each replica's reputation loop syncs the declared inventory, moves breakers whose cool-down ended to half-open and takes the daily warmup decisions every 30 s; the store serializes concurrent changes.

- **Configuration as code:** the inventory is the Helm value `egressInventory` (mounted as `CONCORD_EGRESS_INVENTORY_FILE`), thresholds are `CONCORD_REPUTATION_*`. The KumoMTA egress and per-source warmup rates are rendered from the synced inventory with `concord-core egress render` and shipped with the rest of `deploy/kumomta/`, never edited on the host.
- **Failure behaviour:** when Valkey cannot be read the breaker, anomaly and warmup gates refuse with `UNAVAILABLE` (retryable) instead of sending blind. Results that could not be counted are logged and counted in `concord_reputation_errors_total{operation}`; the delivery result itself is still recorded.
- **Signals:** `concord_reputation_breaker_transitions_total{scope,stream,from,to,cause}`, `concord_reputation_outcomes_total{outcome}`, `concord_reputation_errors_total{operation}` and `concord_warmup_decisions_total{pool,verdict}`; none has an organization label (dedicated pools are labelled `dedicated`). Alert on a rise of `to="open"` across many organizations at once (a platform cause) and on any growth of `concord_reputation_errors_total`.
- **DNS blocklist watchdog** (`CONCORD_DNSBL_ZONES`, [DELIVERABILITY.md §4.9](./DELIVERABILITY.md#49-dns-blocklist-watchdog)): every replica checks every egress IP every 15 min through the node's resolver and quarantines listed sending IPs. Spamhaus needs `CONCORD_SPAMHAUS_DQS_KEY`. Alert on `concord_ip_dnsbl_listed == 1` (page) and on `concord_dnsbl_checks_total{status="error"}` growing for an hour (the watchdog is blind). `concord-core egress blocklist` runs a pass now; `concord-core egress release -ip <ip>` returns a delisted IP to warming ([ip-blocklisted.md](./runbooks/ip-blocklisted.md)).
- **Feedback reports** ([DELIVERABILITY.md §4.8](./DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports)): `FeedbackIngestService` is open only with `CONCORD_REPORT_TOKEN_SECRETS` and `CONCORD_REPORTS_TOKEN` set. Ingestion is off the send path: an outage of it delays reports, never mail. Signals: `concord_feedback_reports_total{kind,outcome}` (a rise of `dropped` means reports reach addresses whose token does not match: a rotated secret removed too early, or someone probing) and `concord_feedback_dmarc_platform_failures_total` ([dmarc-failure-spike.md](./runbooks/dmarc-failure-spike.md)). Until the Stalwart hook exists, saved reports are imported with `concordctl deliverability import-report --recipient <address> <file>` (`CONCORD_CORE_URL`, `CONCORD_REPORTS_TOKEN`).
- **Operator actions:** `concord-core reputation reset` closes a breaker or releases a volume hold after review ([breaker-tripped.md](./runbooks/breaker-tripped.md)); `concord-core egress list|sync|render` inspects and syncs the inventory ([ip-warmup.md](./runbooks/ip-warmup.md)). Both run as one-shot commands of the `concord-core` image with the core's environment and are audited (resets) or idempotent (sync).

### MCP OAuth authorization server

MCP clients obtain access tokens from the OAuth 2.1 authorization server ([MCP_AND_TOOLS.md §6](./MCP_AND_TOOLS.md#6-oauth-21-authorization-as-built)). The state lives in the Mail Core (migrations `00018`, `00019`, on the identity pool); concord-api and concord-mcp are stateless.

Enabling it takes three settings that must agree. All three are derived from `oauth.enabled` and `oauth.advertise` in `deploy/gitops/envs/<env>/apps.yaml` and the hosts there, and `scripts/helm-lint.sh` fails when the rendered values disagree: the core's `CONCORD_OAUTH_RESOURCES` lists the MCP resource (`https://mcp.<domain>/mcp`, exactly `CONCORD_MCP_PUBLIC_URL` + `/mcp`), concord-api sets `CONCORD_OAUTH_ENABLED=true`, and concord-mcp sets `CONCORD_MCP_AUTHORIZATION_SERVER` to the console origin. The ingress must route `/.well-known/oauth-authorization-server` and `/oauth/` on the console host to concord-api, and `/.well-known/oauth-protected-resource/mcp` on the MCP host to concord-mcp. Setting `oauth.enabled: true` rolls them in the right order (sync waves: core, then api, then mcp). Disabling is the reverse order: first a pull request with `oauth.advertise: false` (concord-mcp stops sending clients to the issuer), then one with `oauth.enabled: false`. Live grants stay stored and work again when it is re-enabled.

- **Revoking access:** users revoke a grant in the console (`DELETE /console/v1/oauth/grants/{id}`); clients revoke with RFC 7009. The handling core replica forgets the token at once; other core replicas and concord-mcp cache a valid token for at most 30 s each, so allow up to a minute before a revoked token stops working everywhere. For a suspected mass compromise, shorten `CONCORD_OAUTH_ACCESS_TTL` and roll the core; there is no bulk revoke yet.
- **Purge:** every core replica runs the hourly purge (`oauth purge` loop). It deletes clients that obtained no token within 24 h, clients unused for 90 days with their grants, and codes, tokens and grants a day after they expired or were revoked (the day keeps reuse detection working). Passes repeat at once while a batch of 1000 is full.
- **Signals:** `concord_oauth_events_total{event}` (`client_registered`, `consent_granted`, `token_issued`, `token_refreshed`, `access_token_revoked`, `grant_revoked_by_client`, `consent_revoked`, `code_reuse`, `refresh_reuse`, `exchange_failed`). `refresh_reuse` and `code_reuse` mean a token was replayed: the grant is already revoked, and the warning log line and the `oauth.refresh_reuse` / `oauth.code_reuse` audit entries name the grant and client (never a token). A burst of `client_registered` without `consent_granted` is registration spam; it is limited per address and purged after 24 h. Rate-limited requests answer `429` (`temporarily_unavailable`) with `Retry-After`.
- **Outage behaviour:** with the OAuth store down, token requests answer `503` and concord-mcp answers `503` to access tokens (never accepts them unchecked), so clients retry instead of starting a new authorization; keys are unaffected.

### Console file servers

The web consoles are static exports ([ADR-007 addendum](./adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-22-serving-the-static-exports-in-the-cluster)) served by two small Go services, each built from the console's own export at release time: `concord-console` (organization console and webmail, `web/`) and `concord-staff-console` (`web-staff/`). They hold no state, call nothing and have no secrets; their only egress is telemetry. A console change is released, signed and promoted like any service: a new image digest in `deploy/gitops/envs/<env>/concord-console.values.yaml` (`scripts/gitops-bump.sh`, as for the others), never an edit of files in a running pod.

- **Console host.** `hosts.console` of the environment's `apps.yaml` gets two Ingresses on one certificate-managed host: concord-api takes `/console/v1`, `/v1`, `/jmap`, `/oauth` and `/.well-known/oauth-authorization-server` (`ingress.consolePaths` of its chart), `concord-console` takes `/`. Traefik routes the longer prefix. A new API path on the console host goes into `consolePaths`, or it is answered by the file server's 404 page.
- **Staff console.** There is no Ingress and no public host. `concord-staff-console` admits only the Zero Trust connector (`networkPolicy.ingressFrom`, the same peer as the admin workload of concord-api, namespace and label from `deploy/infra`). The connector's application for the staff host routes `/admin/v1` to the admin workload (`concord-api` with `admin.enabled`, Service `concord-api-admin`) and every other path to the `concord-staff-console` Service; both stay unreachable from anywhere else.
- **Headers.** The headers, including the Content Security Policy with the script hashes of that build, are in the image next to the files and always match them. The server adds `Strict-Transport-Security` outside `dev`. To check a deployment: `curl -sI https://<console host>/` shows the policy, `curl -sI https://<console host>/verify-email` a `308` with `Location: verify-email/`, and a path that does not exist the console's 404 page with status 404.
- **Probes and metrics.** `/livez` and `/readyz` on the admin port, `/metrics` there too (`http_server_request_duration_seconds` is what the canary analysis of `concord-console` reads). The pod fails to start, with the reason in its log, when its image has no complete export: a `CrashLoopBackOff` on `concord-console` right after a release means the release build skipped the web step (`scripts/stage-console-kodata.sh --check` guards it); roll back to the previous digest.
- **Rolling back** is the previous digest in the values file, as for any service; the page hashes and headers go back with it.

### Data exports

Every `concord-core` replica with a blob store runs the export runner: it leases pending exports, writes the ZIP under the organization's `exports/` prefix and deletes it 24 hours later. `concord_privacy_export_jobs_total{outcome}` counts finished jobs; a failed job logs `privacy export failed` with the organization and export IDs only. A job is tried three times, ten minutes apart. An export holds personal data: do not copy one out of the blob store for support work.

## 4. Upgrades & maintenance (all through pull requests)

| Component | Cadence | Method |
| :--- | :--- | :--- |
| Go services | Continuous | Release Please → canary rollout ([DEPLOYMENT.md §6](./DEPLOYMENT.md#6-progressive-delivery)) |
| Go toolchain, modules, actions, base images | Weekly | Renovate PRs, auto-merged for patch updates when CI is green |
| Kubernetes + Talos | Within 60 days of a minor release; security patches within 7 days | OpenTofu PR; nodes are replaced one at a time, staging first with a 48 h soak |
| PostgreSQL minor | Monthly | CloudNativePG rolling update (replica first, then switchover) |
| PostgreSQL major | Yearly | Logical replication to a new cluster, verified cutover, old cluster kept 7 days |
| KumoMTA, Stalwart | Pinned by digest; reviewed monthly | Renovate PR → staging soak with the full e2e and seed tests → one node at a time, drained first |
| ClamAV signatures | Hourly | The `freshclam` sidecar of each scanner pod (`deploy/charts/clamav`) from `database.clamav.net`; a new pod downloads the set in its init container. Move to a private mirror (`freshclam.mirror`) if the pool grows enough to be rate-limited |
| Certificates, DKIM keys, KEKs | Automatic | cert-manager (30 d before expiry), DKIM every 90 d (the Mail Core's DKIM rotator, [DNS.md §2](./DNS.md#dkim-rotation-automatic-zero-downtime); a suspected leak: [key-compromise.md](./runbooks/key-compromise.md)), KEK yearly with background re-wrap |
| Dependencies with CVEs | Critical: 48 h; high: 7 d | Trivy Operator opens the issue; Renovate opens the PR |

### Rotating secrets

Every secret a Concord pod reads is an ExternalSecret against OpenBao ([DEPLOYMENT.md §8](./DEPLOYMENT.md#8-secrets)). ESO refreshes the Kubernetes Secret within an hour of a change in OpenBao, but the services read their environment once at start. To roll the pods onto a new value, change it in OpenBao, then set `secretsRevision` (any new string, for example the date) in `deploy/gitops/envs/<env>/concord-<service>.values.yaml` through a pull request; the canary rolls the pods like a release. A token shared between the core and a caller (`concord/shared/service-tokens`) needs both charts bumped in the same pull request. Keyrings (`*_SECRETS`, `*_KEKS`) are rotated by prepending the new entry, never by replacing it.

Maintenance that can affect customers is announced on the status page 72 h ahead. Zero-downtime is the default; a maintenance window is the exception and needs an incident commander.

### Stripe webhook secret rotation

The Stripe driver ([ADR-027 addendum](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-stripe-is-the-billing-provider)) reads `CONCORD_STRIPE_API_KEY` and `CONCORD_STRIPE_WEBHOOK_SECRET` (comma-separated, so two secrets can be valid at once). Both are in OpenBao `concord/shared/stripe`, keys `api_key` and `webhook_secret`. The webhook is served by the edge role (`POST /webhooks/stripe` on the unsubscribe host). Stripe signs a webhook with every endpoint secret that is valid, so the rotation has no gap:

1. In the Stripe dashboard, roll the endpoint's signing secret and keep the old one valid for a day (Stripe's "expire in" option).
2. Write the new `webhook_secret` in OpenBao, then bump `secretsRevision` in the values of the service that serves the webhook endpoint ([Rotating secrets](#rotating-secrets)).
3. Watch `concord_billing_webhook_signature_failures_total` (alert `ConcordBillingWebhookSignatureFailures`) until the pods run on the new secret. Stripe retries a failed delivery, so no event is lost.
4. After a day, let the old secret expire in Stripe. Rotate `api_key` the same way: create a new restricted key, update OpenBao, roll the pods, then revoke the old key. A failed export pass after a rotation means the old key was revoked first.

### Syncing Stripe payment methods and prices

The methods each plan offers are the catalog setting `billing.payment_methods` ([ADR-027 payment methods addendum](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-payment-methods)). Stripe holds one payment method configuration per plan, and nobody edits it in the Stripe dashboard:

1. Change the platform or plan value of `billing.payment_methods` (`concordctl admin settings platform-set`, or the plan in `plans.yaml` through a pull request), or override it for one organization (`concordctl admin settings override` with a reason and ticket).
2. Run `concordctl admin billing sync --dry-run` to see what would change in Stripe, then `concordctl admin billing sync` to apply it. The same command syncs prices (below). A per-organization override needs no sync: the core passes that organization's methods when it opens Checkout.
3. The nightly reconciliation runs the same comparison and alerts when a configuration in Stripe differs from the catalog, which means someone changed it in the dashboard. Run the sync to restore it.

**Stripe products and prices.** The amounts are `prices_cents` in `internal/core/plan/plans.yaml` (usd; ADR-027 addendum "prices by lookup key"). Nobody creates a price in the Stripe dashboard and no Price ID is configured: the core finds each price by its lookup key `concord_<plan>_<monthly|yearly|usage>_v<price_version>`.

1. First setup, or after editing `prices_cents` through a pull request: run `concordctl admin billing sync --dry-run`. A new deployment lists the meter, a product per plan and each price as `missing`; a changed amount is listed as `changed` with the old and new amount.
2. Run `concordctl admin billing sync`. A missing product, meter or price is created. A changed amount creates a new price that takes the lookup key, and the old price is archived: customers already subscribed keep what they pay, new checkouts use the new amount. Running it again changes nothing. The Stripe key (`api_key` in OpenBao) must be allowed to write Products, Prices and Billing meters.
3. Each core replica caches a lookup key for 5 minutes, so a new amount reaches every replica within that time. A checkout that fails with 503 and "run concordctl admin billing sync" in the core log means a key is not held by an active price: run the sync.
4. Bump `price_version` only for a change a price cannot take by transfer (currency or interval), then sync; the old keys stay on archived prices.

When a payment fails, the organization keeps its plan for `billing.payment_grace_days` (default 7) and then moves to the `restricted` plan until a payment succeeds; nothing is deleted, and an invoice with net terms fails only after its due date. The alerts and what to do for each are in [the billing payments runbook](./runbooks/billing-payments.md).

Methods that confirm later (SEPA, ACH, bank transfer, net terms) show as pending in the organization's billing view for up to several days; that is not an incident. A payment still pending after 10 days is checked in Stripe.

## 5. Access, break-glass & staff actions

- **Normal operation needs no cluster access.** Changes go through Git; diagnosis goes through Grafana.
- **Grafana** signs in through SSO and admits only three groups: `concord-observers` (read), `concord-oncall` (also silence and explore), and `concord-admins` (administer). Any other account is refused, even when the identity provider authenticates it.
- **Read-only cluster access** is granted per engineer by OIDC group, for 8 h at a time, and is logged.
- **Break-glass:** a sealed cluster-admin credential lives in OpenBao. Reading it requires two approvers, pages the whole team, expires after 1 h, and triggers a mandatory review. Talos has no SSH; node access is the Talos API with the same controls.
- **Customer data:** staff see tenant data only through the staff console with a `staff_access_grants` row (reason, ticket, ≤ 4 h, read-only by default). The staff console backend and staff MCP server expose no tenant message, contact or mailbox data until the core implements that table. **Staff roster:** until the `platform_staff` table exists, the roster file (OpenBao `concord/staff/roster`, key `roster`, mounted by the `admin` role of the charts) maps each Zero Trust subject to a staff ID and role; adding or removing a person is a roster change and a rollout (bump `secretsRevision`). The tenant sees these entries in its own audit log ([ADR-026](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md)).
- Access is reviewed quarterly by an automated report of who holds which role.

### Setting overrides (as built)

The staff console's Tenants menu is built (`web-staff/`); the catalog's list of platform values is not served to it yet. This is the procedure ([ADR-032](./adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md), [ADR-026 addendum](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md#addendum-2026-12-16-the-staff-consoles-menus-overrides-and-domain-disputes)).

1. Open the organization in the Tenants menu of the staff console and pick the setting. Only a role that the catalog allows for that key can change it (the `admin` role for all).
2. Enter the value, the reason, the ticket reference and, where it should end, an expiry. An override with no reason or ticket is refused. Prefer an expiry: an override without one stays until staff clear it.
3. The core writes the override and an `audit_logs` row with `actor_type = staff` in one transaction. The organization sees the row in its audit log and sees the setting's source as `override`.
4. The alert on an `AdminService` call without a matching audit row ([ADR-026](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md)) covers the override RPCs. When it fires, treat it as an incident: find the call, check the audit trail and write an incident review.
5. To end an override early, clear it in the same view (reason and ticket again). An expired override falls back by itself.

Overrides never remove a hard rule, so a request to switch off policy gates, unsubscribe handling or suppression is refused, not escalated.

### Resolving a domain dispute (as built)

Rules: [DNS.md, Domain claiming](./DNS.md#domain-claiming-as-built). Staff with the `abuse` or `admin` role work disputes with `concordctl admin domains dispute`; the Domains and disputes menu of the staff console (`web-staff/`) does the same through the staff API. Until the `platform_staff` table of ADR-026 exists, the admin service token acts as the `admin` role and `--staff` names the person for the audit trail.

1. **Find it.** `concordctl admin domains dispute list --staff <id> --status open` lists disputes oldest first (pass the `next:` ID as `--after` for the next page). `show --staff <id> <dispute_id>` prints the organization that opened it, how to reach it (`contact`), the domain registered under the name (its organization, status and whether it was ever verified) and what the verifier finds now at `_concord.<name>` for the opener's token and for the owner's own token: `verified`, `missing` or `unavailable` (a lookup failed; ask again). The owner is never told about the dispute.
2. **Record the ticket and ask for evidence.** The opener already has its fresh token from `POST /v1/domain-disputes` and was told to publish it (TXT, or the CNAME form). Ask the registered owner, through the contact on its organization, to show that it controls the name: its own ownership token, which `show` reads at the same name, is the evidence. Do not tell the owner who disputed.
3. **Decide on the evidence.** The side whose token verifies at the zone's authoritative nameservers owns the domain. If both verify, or neither does, ask for more evidence; do not guess.
4. **Resolve.** `concordctl admin domains dispute resolve --staff <id> --decision transfer|reject --reason <text> --ticket <id> <dispute_id>`. The reason and the ticket are required and stay with the dispute.
   - `reject` closes the dispute and changes nothing else. Both organizations get the audit row `domain.dispute.rejected` with actor type `staff`.
   - `transfer` moves the name to the opener, and the core refuses it with `DISPUTE_STATE_CONFLICT` unless the opener's token verifies now and the owner's does not. It deletes the loser's domain with the rules of `DELETE /v1/domains/{id}` (keys bound to it are revoked, its DKIM keys go) and creates a pending domain for the opener that carries the token it already published, so the opener only publishes the rest of the DNS plan. It does not pause the loser's domain: it is refused with `DOMAIN_IN_USE` while the domain to take has mailboxes, aliases or inbound routes, and staff ask that organization to remove them (or, with its consent, delete the domain) first. The loser gets the `domain.taken_over` webhook and the audit row `domain.dispute.transferred_away`; the opener gets `domain.dispute.transferred_in`; both with actor type `staff`. The two steps run in separate transactions and are safe to repeat: if the call fails half way, run the same `resolve` again.
5. **Tell both organizations.** Keep the evidence reference (the ticket) with the case for the retention of abuse case evidence ([COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule)). A dispute is not deleted when resolved. A name with an open dispute is not reserved: until it is decided, the registered owner keeps it.

Other signals of the claim rules: an unverified domain released after seven days (`domain.released`, actor `system`), a takeover by proof (`domain.taken_over`) and an ownership pause after 72 hours (`domain.ownership_lost`) need no staff action. `ConcordDomainReleaseBlocked` ([dns-drift runbook](./runbooks/dns-drift.md)) means an unverified domain could not be released.

### Granting and correcting credits

Decision: [ADR-027 addendum](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-credits-and-gift-credits). Only the staff `admin` role can grant or reverse.

1. With `concordctl admin credits grant <org_id> --amount <n> --reason <text> --ticket <ref> [--expires <time>]` (the Credits tab of the staff console will call the same RPC). Enter the amount (in the smallest currency unit), the reason, the ticket reference and, optionally, an expiry. A grant above `billing.max_gift_credit_per_grant` is refused.
2. The core inserts a `gift` row in `credit_ledger` and an `audit_logs` row with `actor_type = staff`, in one transaction. The organization sees both in its Billing and usage menu and its audit log.
3. **A mistake is never edited.** The table rejects `UPDATE`, `DELETE` and `TRUNCATE` for every role. To correct a grant, choose Reverse on the entry, with a reason and ticket. This inserts a `reversal` entry that references the original.
4. `ConcordCreditStaffEntryWithoutAudit` fires on a ledger row from staff without a matching audit row, and `ConcordCreditLedgerMismatch` when a balance differs from its entries. Both are checked every `CONCORD_CREDITS_INTERVAL` (1 to 5 minutes, default 5); see [the runbook](./runbooks/credits.md).
5. Not built: the reconciliation of the ledger balance with Stripe, which waits for `usage` entries and the Stripe customer balance (`plans.yaml` has prices since 2026-12-16, but no `usage` entries exist yet).

## 6. Capacity & cost

- **Signals reviewed monthly** (dashboard `capacity`): PostgreSQL disk and connection headroom, NATS stream bytes, SeaweedFS volume fill, Meilisearch RSS, KumoMTA spool, per-IP daily volume vs warmup cap, node CPU/memory at p95.
- **Thresholds:** any resource above 70% of its limit for 7 days opens a P3 issue automatically; above 85%, a P2.
- **Autoscaling limits** (HPA/KEDA max replicas, node pool max) are set to 3× the current peak and reviewed after every 2× growth in volume.
- **Load model:** `test/load` holds the k6 send-path scenarios (`smoke.js` in the merge queue, `full.js` nightly), with the send SLO as thresholds; `full.js` also reads the core's own `SendMessage` histogram at teardown and fails below 99% within 35 ms (a fresh stack is needed, the histogram is cumulative), and `authenticate.js` calls the core's `CredentialService/Authenticate` directly (nightly) and reads the core's histogram before and after the run (so the warm-up and earlier traffic do not count, and the stack need not be fresh), failing below 99% within 2 ms (the central duration buckets include 1 ms and 2 ms for this); its client-side `http_req_waiting` p99 < 20 ms only catches a broken cache, because the Docker loopback proxy and k6 add more noise than a 2 ms budget. Rates come from `LOAD_RATE` and `LOAD_DURATION`. On the compose stack the seed organization is on probation, so most nightly sends are refused 429 by quota and the run measures intake latency and the policy path. The sizing tiers in [ARCHITECTURE.md §8](../ARCHITECTURE.md#8-reference-infrastructure-sizing-tiers) need the same scenario against a sized cluster with an organization whose quota covers the run; that has not been done yet.
- **Cost:** OpenCost exports cost per namespace; the `unit-economics` dashboard shows cost per million messages and per mailbox-month, fed by `usage_daily`.

### Usage metering

`usage_daily` (migration `00007`) is the durable usage record of [ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md): one row per organization, UTC day and stream. The usage aggregator (`internal/core/usage.Aggregator`, `CONCORD_USAGE_AGGREGATOR`) runs in every Mail Core replica. Each pass calls `concord_meter_usage`, a `SECURITY DEFINER` function owned by `concord_platform`. In one statement it claims up to a batch of messages and events whose `metered_at` is still empty, oldest first and skipping rows another replica holds (`FOR NO KEY UPDATE SKIP LOCKED`). It then stamps `metered_at` and adds them to `usage_daily`. Stamping and counting commit together, so re-runs, crashes and concurrent replicas never count a row twice or skip one. Late events (for example a bounce days after the send) are counted on the day they happened, whenever they arrive. Sandbox messages (`concord_test_` keys) and their events are stamped but not counted.

- **Lag:** `CONCORD_USAGE_AGGREGATOR_INTERVAL` (1 min) while idle. A backlog is worked off in back-to-back passes of `CONCORD_USAGE_AGGREGATOR_BATCH` messages and events.
- **First deployment:** rows written before `00007` have no `metered_at`, so the first passes meter the whole existing ledger. On a large ledger this takes `rows / batch` passes. `00008` builds the two partial indexes (`WHERE metered_at IS NULL`) concurrently; they shrink as the backlog drains.
- **Signals:** `concord_usage_metered_total{kind="message|event"}` (rate of rows metered), `concord_usage_meter_failures_total` and `concord_usage_meter_duration_seconds`. None of them has an organization label. A failure count that keeps growing while `concord_usage_metered_total` stays flat means the record is falling behind: check the database and the core's logs (`usage metering failed`). Usage then lags but is never lost; the pending rows are counted once metering resumes.
- **Write cost and bloat:** stamping `metered_at` is not a HOT update (the column is in the partial indexes' predicate), so each metered row leaves a dead heap tuple and new entries in every index of `messages` or `message_events`. Expect roughly twice the dead tuples and index growth on both tables, and a burst during the first deployment's catch-up. Watch `n_dead_tup` and `last_autovacuum` in `pg_stat_user_tables` for both tables, and their index sizes (`pg_relation_size` of each index). If autovacuum falls behind, lower `autovacuum_vacuum_scale_factor` on those two tables in a migration (never by hand), or reduce `CONCORD_USAGE_AGGREGATOR_BATCH` during a large catch-up. The ADR-027 addendum plans the move to an unmetered queue table before the ledger is partitioned.
- **Access:** tenants (`concord_app`) can only read their own rows (row-level security). Only the metering function writes them, and `concord_platform` can read just the ledger columns it meters (no addresses or content) and set `metered_at`.
- **Reconciliation:** the nightly job of ADR-027 compares `usage_daily` with counts from the ledger. To recount one organization and day after a bug fix, write a migration or a reviewed one-off job that deletes the affected `usage_daily` rows and clears `metered_at` on the matching ledger rows in one transaction. Never edit counters by hand.
- **Quota and billing reads:** `usage.Service.Totals` returns an organization's totals for a day and its month to date (all streams). The quota gate will use it to re-seed its Valkey counters, and the billing adapter will read usage through `UsageService`. Real-time enforcement stays in Valkey; policy behaviour is unchanged.

### Billing export and reconciliation

Billing is an adapter behind `internal/billing` ([ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md) and its 2026-12-15 addendum). It is off unless `CONCORD_BILLING_DRIVER` is set, which is the state of a self-hosted deployment without billing. The exporter (`internal/core/billingexport`) runs in every Mail Core replica.

- **What is exported.** Once per `CONCORD_BILLING_EXPORT_INTERVAL` (1 h), for every organization and closed UTC day in the last `CONCORD_BILLING_EXPORT_LOOKBACK_DAYS` (35), the difference between the recipients accepted in `usage_daily` (the unit of the daily quota, all streams) and what the ledger table `billing_exports` already holds. A day is closed `CONCORD_BILLING_EXPORT_GRACE` (1 h) after midnight UTC, so the aggregator has caught up. Sandbox traffic is not in `usage_daily` and is never exported.
- **Exactly once in effect.** A report has the idempotency key `<org>:<day>:recipients_accepted:r<revision>`. The ledger admits each revision once (primary key), and providers must ignore a key they have seen. A crash between the provider call and the ledger write repeats the call with the same key. Usage that the aggregator adds after a day was exported is exported as the next revision, with the difference only.
- **Drivers.** `file` appends one JSON object per line to `CONCORD_BILLING_FILE_PATH` (mode 0600) and reads the keys already written when it opens, so a restart never repeats a line. One replica must own the file: run it with `replicaCount: 1` or give each replica its own volume and merge by `idempotency_key`. `memory` is for tests and development and is refused in production. A real provider is a new driver that passes `billingtest.Run`; ADR-027 has not chosen one yet.
- **Data sent to the provider.** An opaque organization ID, the organization's display name (at customer sync), a UTC day, the metric name and a count. No recipient, message, domain or user data ([COMPLIANCE.md §1](./COMPLIANCE.md#1-roles)).
- **Reconciliation.** After each pass the exporter compares `usage_daily` with the ledger over the lookback window and exports `concord_billing_reconciliation_drift_ppm` (alert `ConcordBillingReconciliationDrift` above 1000 ppm, 0.1%, as ADR-027 requires) and `concord_billing_unexported_recipients`. A healthy system shows only the last aggregation lag. The launch checklist requires one full billing cycle with the drift at zero for the beta organizations. The comparison with `email_events` and with the provider's own report that ADR-027 names waits for those sources (see the addendum).
- **Signals.** `concord_billing_export_records_total{result="reported|failed|overexported"}`, `concord_billing_export_passes_total{result}`, `concord_billing_export_last_success_timestamp_seconds`. None has an organization label. Alerts and the runbook: [billing-export.md](./runbooks/billing-export.md).
- **Plans.** The plans are `internal/core/plan/plans.yaml`: changing a limit is a pull request. Staff assign a plan with `concordctl admin org plan --plan <name> <org_id>` (operator workload only; audited as `organization.plan.<name>`); it applies to the next send on every replica. Non-payment is the `restricted` plan through the same command; no data is deleted.
- **Rotating provider keys.** A provider driver reads its key from the environment or OpenBao, never from the repository. Rotate it by writing the new secret in OpenBao (or the sealed secret in `deploy/gitops`), then roll the core; a failed pass with `report` failures after a rotation means the old key was revoked first. The `file` and `memory` drivers have no key.

### Message body purge

The body purge job (`internal/core/retention.Purger`, `CONCORD_BODY_PURGE`) enforces the body retention of [COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule) in every Mail Core replica. Each pass calls `concord_list_purgeable_bodies` (migration `00010`), a read-only `SECURITY DEFINER` function owned by `concord_platform`: per organization and stream it lists the messages that still have a body and are older than their retention (`tx_body_purge_days`, default 30 days, for transactional mail; 90 days for marketing), skipping those with a queued or deferred recipient until the 90-day ceiling, oldest first. For each, the job deletes the body from the blob store and then, in a tenant transaction as `concord_app`, clears `blob_key` and sets `body_purged_at`. One body that fails is logged and counted and the rest of the batch continues; the next pass retries it.

- **Delay:** `CONCORD_BODY_PURGE_INTERVAL` (10 min) while idle. A backlog is worked off in back-to-back passes of `CONCORD_BODY_PURGE_BATCH` (500) bodies.
- **First deployment:** `00011` builds the partial index `messages_body_retained_idx` (`WHERE blob_key IS NOT NULL`) concurrently; it covers every message with a body at first and shrinks to about 90 days of traffic as the backlog drains. The first passes purge every body that is already past its retention.
- **Replicas and crashes:** replicas may list the same bodies; both steps are idempotent (a missing body counts as deleted, and the mark applies only while the message still points at that body). Delete-then-mark means a crash between the steps is finished by the next pass and never orphans a body.
- **Delivery after a purge:** a message whose body is gone bounces its pending recipients at once with the detail "message content expired before delivery" (outbox relay and `DeliveryService`); it is not retried.
- **Signals:** `concord_body_purge_total{stream}`, `concord_body_purge_failures_total` and `concord_body_purge_duration_seconds`, none with an organization label. Failures that keep growing while `concord_body_purge_total` stays flat mean bodies are kept past their retention: check the blob store and the database, and the core's logs (`body purge failed`, `body purge of one message failed`, which carry only organization and message IDs).
- **Access:** `concord_platform` gains read access to `messages.blob_key`, `organizations.(id, tx_body_purge_days)` and `message_recipients.(org_id, message_id, status)` only: no addresses, subjects or content, and no writes.
- **Changing an organization's retention:** `organizations.tx_body_purge_days` (0 to 90, enforced by a CHECK) is changed through a reviewed migration or one-off job until the settings API exposes it, never by hand.

### Organization suspension, deletion and purge

Both suspension and deletion lock an organization: its API keys, OAuth tokens and mailbox app passwords stop authenticating, and the policy engine refuses its sends. The core publishes `InvalidateOrg` after the change commits, so other replicas drop cached keys within milliseconds (30 s at most if a message is lost). Data is kept.

- **Suspend, resume and restore (staff).** The core's `AdminService` accepts only the `CONCORD_ADMIN_TOKEN` service token (at least 32 bytes, different from the other service tokens; unset leaves the service off). Use `concordctl admin org suspend <org-id> --code <code>`, `resume <org-id>` and `restore <org-id>` with `CONCORD_CORE_URL` and `CONCORD_ADMIN_TOKEN` set. Each change is audited with the actor `concord-admin`. `resume` lifts a staff suspension; `restore` cancels an owner's deletion request and is refused once the 30-day grace period has passed.
- **Purge job.** `internal/core/organization.Purger` (`CONCORD_ORG_PURGE`, default on) runs hourly in every replica and handles up to 10 organizations per pass whose grace period ended. For each: delete its message bodies from the blob store, then every other object under the organization's blob prefix (`<org_id>/`, which also catches a body written for a message whose transaction failed; S3 drivers only, the PostgreSQL driver's blobs are rows), write the audit event `organization.purge_started`, then delete the PostgreSQL rows (cascade). The same transaction that deletes the organization writes a record in `purged_organizations` (organization ID and time, nothing else). `audit_logs` has no foreign key and remains for its 24 months. A failed organization is retried on the next pass, and the order (external data first, rows last) means a rerun finishes the job.
- **Cleanup in other services.** `concord-inbox` (reconcile role, every 10 minutes) lists the open `purged_organizations` records through `InboxSyncService.ListPurgedOrganizations`, and per organization erases its search documents (`EraseOrg`), deletes its inbound attachments (`inbound/<org_id>/`) and mailbox exports (`exports/<org_id>/`) from object storage, then reports `CompleteOrganizationCleanup`, which closes the record. A failure leaves the record open and the next pass repeats every step; closed records are deleted after 30 days. The reconcile role needs the same `CONCORD_INBOX_ATTACHMENTS`, `CONCORD_INBOX_EXPORTS`, bucket and endpoint settings as the roles that write the files, and `List` and `Delete` on those buckets. The Stalwart accounts, lists and domains of the organization are deleted by the ordinary reconcile pass, since the organization has left the core's state, after the reconciler erased each mailbox's documents from the index; a mail server that was down at the purge catches up when it returns, because the principals themselves are the record of what is owed. Runbook: [inbox-reconcile.md](./runbooks/inbox-reconcile.md#purged-organizations-concordinboxorgcleanupstalled-concordinboxorgcleanupfailing).
- **Database role.** The purge runs through five `SECURITY DEFINER` functions (`concord_list_purgeable_organizations` and `concord_purge_organization` from migration `00027`; `concord_purge_and_record_organization`, `concord_list_purged_organizations` and `concord_complete_organization_cleanup` from `00028`; the core calls `concord_purge_and_record_organization`, and `concord_purge_organization` stays for replicas of the previous release until a later contract migration drops it) that the `concord_app` role may execute and PUBLIC may not. They are owned by their own `NOLOGIN` role `concord_org_purger`, which alone holds `DELETE` on `organizations` and `message_blobs` and all rights on `purged_organizations`; `concord_platform` (the body purge, usage and DKIM scans) and `concord_app` have no right on any of them. Deleting the organization row cascades through the tenant tables as their owner.
- **Signals.** Core: `concord_organization_purge_total` and `concord_organization_purge_failures_total` (alert `ConcordOrganizationPurgeFailing` after six hours of failures); a rising failure counter means a blob store or database error, see the core log lines `organization purge failed`. concord-inbox: `concord_inbox_org_cleanups_total{outcome}`, `concord_inbox_org_cleanup_errors_total{step,error_class}` and `concord_inbox_org_cleanup_lag_seconds` (alerts `ConcordInboxOrgCleanupStalled`, `ConcordInboxOrgCleanupFailing`).
- **What the purge does not remove.** Backups (until they expire after 35 days) and audit logs (24 months). Organizations purged before migration `00028` left no record: erase their documents with `concord-inbox search-erase --org <org_id>` and delete their `inbound/<org_id>/` and `exports/<org_id>/` prefixes once. A suspended organization's mailboxes stay reachable by IMAP and POP3 directly at Stalwart; the core blocks only the paths it verifies.

### Feedback report purge

The feedback purge job (`internal/core/feedback.Purger`, `CONCORD_FEEDBACK_PURGE`, default on) enforces the 13-month retention of DMARC and TLS-RPT reports ([COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule)) in every Mail Core replica, hourly. Each pass calls `concord_purge_feedback_reports(before, limit)` (migration `00021`), a `SECURITY DEFINER` function owned by `concord_platform` that deletes at most 1,000 reports per call (10,000 at most) whose period began before the cutoff, oldest first; their rows go with them (`ON DELETE CASCADE`). Passes repeat until a batch comes back short.

- **Access:** `concord_platform` may read `feedback_reports.(org_id, id, day)` and delete reports through its own RLS policies, nothing else: no counts, source IPs or reporter names.
- **Replicas:** concurrent passes may pick the same reports; a report deleted by one is simply not deleted again.
- **Signals:** the log lines `feedback reports purged` (count) and `feedback report purge failed`.

**Partitioning.** PLAN.md §3 range-partitions `messages`, `message_recipients`, `email_events`, `audit_logs` and `webhook_deliveries` by month with `pg_partman`. The current tables were created unpartitioned. Turning an existing table into a partitioned one is not an expand-only change: it needs a new partitioned table, dual writes or a batched copy, and a cut-over in a later release. That work is planned per table together with the retention jobs of [COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule). Partition maintenance will be a Mail Core job that creates partitions three months ahead and detaches expired ones with plain DDL, so it does not depend on the `pg_partman` extension being installed. `usage_daily` is not partitioned: it holds one row per organization, day and stream (about 730 rows per organization per year), and it is kept for the life of the organization.

## 7. Status page & customer communication

- Components: Send API, SMTP submission, Inbound mail, IMAP/Webmail, MCP, Console, DNS verification, Webhooks.
- Component status is driven by the synthetic canaries (two consecutive failures → "Degraded"). People write the incident text.
- The status page is hosted outside the production infrastructure and its DNS zone.
- Per-tenant events (a paused stream, a degraded domain, an abuse hold) never appear on the public page; they go to the tenant by email, webhook, and console banner.
