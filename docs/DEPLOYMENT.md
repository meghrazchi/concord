# Deployment Guide — From Commit to Production, Fully Automated

> Decisions: [ADR-017](./adr/ADR-017-kubernetes-talos-gitops-deployment.md) · [ADR-018](./adr/ADR-018-container-images-and-supply-chain-security.md) · [ADR-019](./adr/ADR-019-github-actions-ci-cd-and-quality-gates.md) · [ADR-022](./adr/ADR-022-zero-trust-runtime-security.md)

## 1. Pipeline overview

```mermaid
flowchart LR
    DEV["git push / PR"] --> CI["ci.yml + security.yml<br/>lint · test · build · scan"]
    CI --> MQ["Merge queue<br/>+ e2e.yml"]
    MQ --> DEV2["develop"]
    DEV2 --> RB["release/X.Y.Z PR<br/>VERSION + CHANGELOG"]
    RB -->|merge commit| MAIN["main"]
    MAIN --> TAG["CI tags vX.Y.Z"]
    TAG --> REL["release.yml<br/>ko build · cosign · SBOM · SLSA"]
    REL --> STG["deploy.yml → PR bumps digests<br/>deploy/gitops/envs/staging"]
    STG --> ARGO1["Argo CD sync staging<br/>migrations PreSync → Rollouts canary"]
    ARGO1 --> GATE["smoke + deliverability gate<br/>+ SLO analysis"]
    GATE --> APPROVE{{"GitHub environment<br/>'production' approval"}}
    APPROVE --> PROD["PR bumps envs/prod → auto-merge"]
    PROD --> ARGO2["Argo CD sync prod<br/>canary 5→25→100%"]
```

No human runs `kubectl`, `helm`, `tofu apply`, or edits DNS by hand. The only manual action is the production approval click.

## 2. Environments

| Env | Cluster | Data | Mail egress | Promotion |
| :--- | :--- | :--- | :--- | :--- |
| `local` | Docker Compose / kind + Tilt | Ephemeral | Mailpit sink only | — |
| `dev` | Shared Talos cluster | Ephemeral, seeded | Sink only | Every merge to `main` (latest digest) |
| `staging` | Prod-like, smaller | Synthetic tenants | 1 warmed IP to seed mailboxes only | Every release tag |
| `prod` | Multi-zone | Real | Warmed pools | Approval after staging gates |

## 3. Images

- Built with **ko** (`.ko.yaml`): `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w -X …/version.Version={{.Env.VERSION}}"`, platforms `linux/amd64,linux/arm64`, base `cgr.dev/chainguard/static`.
- Tags: `vX.Y.Z` plus the immutable digest. **Manifests always reference digests.**
- Signed (cosign keyless), with SBOM (SPDX) and SLSA provenance attestations. Kyverno rejects anything else: the `verify-image-signatures` ImageValidatingPolicy (`deploy/policies/signed-images`, its own Argo CD application `concord-image-signatures`) denies any Concord image (`ghcr.io/<owner>/<repo>/github.com/<owner>/<repo>/cmd/*`) in the `concord` namespace without a keyless cosign signature from this repository's `release.yml` through `https://token.actions.githubusercontent.com`, and it fails closed when the signature cannot be checked. It is enabled in staging and prod only; dev runs locally built, unsigned images. Digests are still required by `require-image-digest`. The issuer and signer are the defaults of `scripts/verify-images.sh`, and `scripts/check-image-policy-identity.sh` (in `make helm-check`) fails if they drift. The Kyverno CLI cannot verify a signature offline, so `make policy-test` covers only the matching; signatures are verified at admission and by `make verify-images`.

## 4. Kubernetes layout

| Namespace | Contents | Node pool |
| :--- | :--- | :--- |
| `concord` | core, api, mcp, smtp, inbox, dns, scheduler, worker | `app` |
| `concord-mail` | KumoMTA StatefulSet, Stalwart StatefulSet (hostNetwork) | `mail` (tainted `concord.io/mail=true:NoSchedule`) |
| `concord-data` | CloudNativePG, NATS, Valkey, SeaweedFS, Meilisearch, ClamAV | `data` |
| `platform` | Argo CD, Argo Rollouts, cert-manager, trust-manager, ESO, OpenBao, Kyverno, KEDA, Traefik, Istio ambient, Unbound | `app` |
| `monitoring` | OTel Collector agent (DaemonSet) and gateway, blackbox exporter, the rules, probes and PodMonitor of `deploy/observability`; VictoriaMetrics (operator, VMCluster, vmagent, vmalert, Alertmanager, kube-state-metrics), Loki, Tempo, Grafana ([Observability backends](#observability-backends)); Pyroscope is not deployed yet | `app` |
| `kube-system` | Cilium, Hetzner cloud controller manager | every node |

### Repository layout

| Path | What it is |
| :--- | :--- |
| `deploy/charts/concord-lib` | Library chart every service chart renders from: workload (Argo Rollout or Deployment), Service, ServiceAccount, PDB, HPA or KEDA ScaledObject, NetworkPolicy, Istio AuthorizationPolicy, ExternalSecrets, Ingress with cert-manager Certificates and Traefik limits. Its `validate` template refuses unsafe values at render time (below). |
| `deploy/charts/concord-{core,api,mcp,smtp,worker,inbox,scheduler}` | One chart per binary. `values.yaml` sets or documents every environment variable the binary reads; `scripts/check-env-wiring.sh` fails CI when one is missing. `concord-api` also renders the edge role (`concord-api-edge`); `concord-inbox` renders the MTA hook and the reconciler (`concord-inbox-reconciler`, a singleton: one pod, replaced with `Recreate`, because two reconcilers race) |
| `deploy/charts/clamav` | The scanner pool in `concord-data`: `clamd` with a `freshclam` sidecar, run directly as the image's `clamav` user with a read-only root filesystem (the image's root `/init` is bypassed), two pods across zones, reachable on 3310 from the core and the inbox hook only |
| `deploy/charts/concord-platform` | Cluster-wide pieces of the `concord` environment: the OpenBao `ClusterSecretStore`, ACME and internal-CA `ClusterIssuer`s, trust-manager `Bundle`, the `concord` and `concord-data` namespaces, default-deny NetworkPolicy and the canary `ClusterAnalysisTemplate`s |
| `deploy/gitops/apps` | App of apps (`concord-apps` chart). One `Application` per platform component (upstream chart pinned by version, values from `deploy/gitops/platform/`) and per Concord chart. Hosts, OAuth and `CONCORD_ENV` are set here once per environment and handed to every chart that needs them |
| `deploy/gitops/envs/<env>/` | `apps.yaml` (environment, hosts, OAuth flags, enabled components), one values file per chart with the image **digest** (rewritten by `scripts/gitops-bump.sh`), the egress inventory, and optional `platform/<component>.values.yaml` overrides |
| `deploy/gitops/observability` | Kustomize base deploying `deploy/observability` into `monitoring` (rules, probes, PodMonitor, the collector configs and the Grafana dashboards as ConfigMaps), with the agent's TLS overlay and certificate, the gateway's headless Service, RBAC, the backends' ExternalSecrets and the namespace's NetworkPolicies (default deny). `envs/<env>/observability` patches the probe targets per environment. Argo CD builds it with `--load-restrictor LoadRestrictionsNone` |
| `deploy/gitops/bootstrap/<env>.yaml` | The one `Application` applied by hand when a cluster is created (`concord-root`); everything else follows from Git. Before it: `helm install` Cilium and the Hetzner cloud controller with `deploy/gitops/platform/{cilium,hcloud-ccm}.values.yaml` (no node is Ready without them) and create `kube-system/hcloud` (key `token`); Argo CD adopts both releases and ESO then keeps the token in sync from OpenBao |
| `deploy/policies` | Kyverno admission policies, also synced by Argo CD (`signed-images/` holds the image signature policy, applied in staging and prod only) |

Sync waves order the platform: Cilium and the cloud controller, then namespaces, CRDs and controllers, then OpenBao, ESO, cert-manager, the data services, `concord-platform`, `concord-observability` (wave -25), the observability backends (-22) and Grafana and the collectors (-20), then ClamAV (wave -28), `concord-core` (wave 0, with its PreSync migration), `concord-api`, `concord-smtp`, `concord-worker` and `concord-inbox` (wave 1) and `concord-mcp` (wave 2).

### Observability backends

The stores and evaluators of `deploy/observability` ([ADR-024](./adr/ADR-024-observability-stack-lgtm-and-slos-as-code.md)) are platform Applications in `monitoring`, each an upstream chart pinned to one exact version in `deploy/gitops/apps/values.yaml`, with its values in `deploy/gitops/platform/<name>.values.yaml`:

| Application | Chart | What runs | HA |
| :--- | :--- | :--- | :--- |
| `victoria-metrics` | `victoria-metrics-k8s-stack` 0.100.1 (VictoriaMetrics v1.158.0) | The operator, a `VMCluster` named `vmcluster` (3 vmstorage, 2 vmselect, 2 vminsert), vmagent, vmalert, Alertmanager (v0.35.0), kube-state-metrics | `replicationFactor: 2` across zones; vmagent ×2 scraping the same targets, deduplicated at 30 s; vmalert ×2; Alertmanager ×3 in one gossip cluster; PDBs, zone spread and hostname anti-affinity |
| `loki` | `loki` 21.6.6 from `grafana-community` (Loki 3.7) | Simple scalable mode: write, read and backend ×3, nginx gateway ×2 | Replication factor 3, zone spread, PDBs |
| `tempo` | `tempo-distributed` 2.26.2 from `grafana-community` (Tempo 2.10.10) | Distributors ×2, ingesters ×3, queriers and query frontends ×2, compactor | Replication factor 3, zone spread, PDBs |
| `grafana` | `grafana` 14.7.1 from `grafana-community` (Grafana 13.3) | One replica with the dashboards sidecar | Stateless: everything is provisioned from Git; a second replica needs a shared database first |

The operator converts the Prometheus CRDs of `deploy/observability` (PodMonitor, Probe, PrometheusRule, and the charts' ServiceMonitors) into its own objects; vmagent scrapes them, vmalert evaluates the rules. No sync job, default rules or dashboards run: nothing is fetched at deploy time, and the only alerts are the repository's. The node exporter is off (it needs the host's network, PID namespace and filesystem, and nothing reads `node_` metrics).

Tempo is held on the 2.x chart line: Tempo 3 replaces the ingesters with a Kafka-compatible write path, and the platform runs no such broker. Moving to Tempo 3 means deploying one first.

**Who talks to whom** (each address is checked, below):

| Consumer | Address | Defined in |
| :--- | :--- | :--- |
| Canary `ClusterAnalysisTemplate`s, KEDA (concord-worker), Grafana, vmalert (datasource) | `http://vmselect-vmcluster.monitoring.svc:8481/select/0/prometheus` | `deploy/charts/concord-platform` `analysis.prometheusAddress`, `deploy/charts/concord-worker` `keda.prometheus.serverAddress`, `grafana.values.yaml`, the chart |
| vmagent, vmalert (remote write) | `vminsert-vmcluster.monitoring.svc:8480` | the chart |
| vmalert (notifiers, one per replica) | `vmalertmanager-vmcluster-<n>.vmalertmanager-vmcluster.monitoring.svc:9093` | the chart |
| Collector gateway (traces) | `tempo-distributor.monitoring:4317` (OTLP gRPC) | `deploy/observability/collector/gateway.yaml` |
| Collector gateway (logs) | `http://loki-gateway.monitoring/otlp` (OTLP HTTP) | `deploy/observability/collector/gateway.yaml` |
| Grafana | `loki-gateway:80`, `tempo-query-frontend:3200`, `vmalertmanager-vmcluster:9093` | `grafana.values.yaml` |
| Loki, Tempo (object storage) | `seaweedfs-filer.concord-data.svc:8443` (HTTPS, concord-internal CA), buckets `concord-loki`, `concord-tempo` | `loki.values.yaml`, `tempo.values.yaml`, `seaweedfs.values.yaml` |

**Retention** ([COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule)): metrics 13 months (`retentionPeriod: "13"`), logs 30 days (Loki's compactor, `retention_period: 720h`), traces 14 days (Tempo's compactor, `block_retention: 336h`). The buckets' TTLs (35 and 21 days) are backstops above them.

**Secrets** (ExternalSecrets of `deploy/gitops/observability/externalsecrets.yaml`, OpenBao KV `concord/monitoring/*`; the `openbao` ClusterSecretStore admits the `monitoring` namespace): `loki-s3` and `tempo-s3` (`access_key_id`, `secret_access_key` of identities limited to their bucket, added to `concord/data/seaweedfs` `s3_config`), `alertmanager-receivers` ([OPERATIONS.md §1](./OPERATIONS.md#where-alerts-go)), `grafana-admin` (`user`, `password`; break-glass and the sidecar's reloads) and `grafana-sso` (`client_id`, `client_secret`, `auth_url`, `token_url`, `api_url`, `root_url`).

**Exposure:** none. Every backend is a ClusterIP Service; there is no Ingress. Staff open Grafana through the ops access proxy (behind SSO, not in code yet) or `kubectl port-forward`; Grafana allows no anonymous access, no login form and no sign-up, and maps identity-provider groups to roles ([THREAT_MODEL.md](./THREAT_MODEL.md) T44).

**Network:** `monitoring` denies all traffic by default (`deploy/gitops/observability/networkpolicies.yaml`) and allows, by pod and port: OTLP from `concord` to the agent, agent to gateway, gateway to the Loki gateway and the Tempo distributors, Loki and Tempo among themselves and to the SeaweedFS filers' 8443, vmagent to every pod of the namespace, the services' admin port (9090), the platform and data namespaces and the kubelets (10250), vminsert to vmstorage, vmselect from vmalert, Grafana, KEDA's operator and Argo Rollouts, vmalert to vmselect, vminsert and Alertmanager, Alertmanager gossip and HTTPS out to its receivers, Grafana to its datasources and HTTPS out (SSO), DNS for everyone and the Kubernetes API for the pods that watch it.

**Pod security:** every new pod runs non-root with a read-only root filesystem, no privilege escalation, all capabilities dropped and the RuntimeDefault seccomp profile (VictoriaMetrics: `VM_ENABLESTRICTSECURITY` and `useStrictSecurity`; the other charts' security contexts). The one exception in the namespace is the OpenTelemetry agent, which reads `/var/log/pods` from a hostPath as root; so `monitoring` (declared in `concord-platform`) enforces the `privileged` Pod Security Standard and audits and warns on `restricted`, which surfaces any other pod that falls short.

**Not deployed yet:** Pyroscope; the exporters of cert-manager, CloudNativePG, Valkey and NATS are not scraped (no ServiceMonitor or PodMonitor in their values), so the dependency alerts on `certmanager_`, `cnpg_` and `redis_` metrics and KEDA's `jetstream_consumer_num_pending` trigger have no data until they are.

### Per-service chart defaults

Kyverno enforces the security context, digests and resource limits at admission. The library chart produces them for every service:

```yaml
replicas: 3 core, api, smtp; 2 mcp, edge, worker, inbox hook; 1 in dev   # prod refuses fewer than minProdReplicas, except a declared singleton (the inbox reconciler)
securityContext:            # pod: runAsNonRoot, uid/gid 65532, seccomp RuntimeDefault
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false
  capabilities: { drop: ["ALL"] }
automountServiceAccountToken: false
image: repo@sha256:…        # digest wins over tag
resources:                  # requests set, memory limit set, no CPU limit
env: GOMEMLIMIT = 90% of the memory limit
probes:
  startup:   /livez  (admin port)
  liveness:  /livez
  readiness: /readyz
preStop: sleep 5 s
terminationGracePeriodSeconds: 45 (worker 90)   # must exceed preStop + drain delay + shutdown timeout
topologySpreadConstraints: zone (DoNotSchedule) + hostname, maxSkew 1; preferred pod anti-affinity
podDisruptionBudget: minAvailable 2 (core, api, smtp) or maxUnavailable 1
autoscaling:
  hpa:  { cpu: 70% }                                          # core 3–9, api 3–12, smtp 3–12, mcp 2–8
  keda: { jetstream_consumer_num_pending CONCORD_TX|CONCORD_MKT: 1000, cpu: 70% }  # worker 2–20
networkPolicy: default deny; ingress only from the listed callers, egress only to DNS and the listed services
```

`helm template` fails when values break a rule: a variable that looks like a secret (`*_TOKEN`, `*_SECRET(S)`, `*_PASSWORD`, `*_KEY`, `*_KEKS`, `*_DATABASE_URL`, `CONCORD_VALKEY_URL`) set as plain `env`; a `secretEnv` or `secretFiles` entry naming a Secret or key no ExternalSecret defines; HPA and KEDA both on; too few replicas for production; a PDB that blocks every eviction; or a grace period shorter than the shutdown it must cover.

### Graceful shutdown contract (every Go service)

1. On SIGTERM, `/readyz` returns 503 immediately and the service waits 5 s for endpoint propagation.
2. Stop accepting new connections (HTTP `Shutdown`; SMTP returns `421 4.3.2 shutting down`).
3. Drain in-flight requests and NATS messages (stop fetching, finish, ack), with a 30 s budget.
4. Flush OTel exporters and close pools.

## 5. Database migrations

- `concord-core migrate up` runs as an Argo CD **PreSync** Job (`concord-core-migrate-<image digest prefix>`, so each release runs once) before the core rolls. It connects as the `concord_migrator` role: `CONCORD_DATABASE_URL` comes from the `concord-core-migrator` ExternalSecret (OpenBao `concord/core/migrator`), the Job's only Secret. A PreSync NetworkPolicy lets the Job reach only DNS, PostgreSQL and the OTLP collector. A failed Job fails the sync, and nothing rolls.
- The Job needs only these variables; the command reads no other core setting (no KEKs, service tokens, S3, Valkey or driver variables), so the Job's pod holds no secret besides the migrator's credentials:

  | Variable | Required | Meaning |
  | :--- | :--- | :--- |
  | `CONCORD_DATABASE_URL` | yes | Connection string of `concord_migrator`. The password belongs in a mounted `PGPASSFILE` (or the URL); never logged |
  | `CONCORD_ENV` | no (`dev`) | `prod` in production |
  | `CONCORD_MIGRATE_TIMEOUT` | no (`30m`) | Budget of the whole run, including the wait for the advisory lock another run holds (at most 24h) |
  | `CONCORD_LOG_LEVEL`, `CONCORD_SERVICE_NAME` | no | Logging, as for every service |
  | `PGPASSFILE`, `PGSSLROOTCERT`, … | no | Standard libpq variables read by the driver |

  A missing or invalid variable fails at once with exit status 2 and a message naming it (`CONCORD_DATABASE_URL: is required: …`); a database error exits with status 1.
- Migrations must be **expand/contract**: release N adds, release N+1 removes. squawk blocks unsafe DDL in CI.
- CloudNativePG continuous WAL archive goes to off-site object storage. Point-in-time restore into a scratch cluster is tested automatically **weekly** (`dr-drill` CronJob), asserting a restore time under 30 min. Backups and restore tests for every other stateful system are in [OPERATIONS.md §3](./OPERATIONS.md#3-backup-restore--disaster-recovery).

## 6. Progressive delivery

Argo Rollouts canary for `concord-core`, `concord-api`, `concord-smtp`, `concord-mcp` (`concord-lib.canarySteps`, `maxSurge 1`, `maxUnavailable 0`):

```yaml
steps:
  - setWeight: 5
  - analysis: { templates: [{ templateName: slo-error-rate, clusterScope: true }, { templateName: slo-latency-p99, clusterScope: true }] }
  - setWeight: 25
  - pause: { duration: 10m }
  - analysis: { templates: [{ templateName: slo-error-rate, clusterScope: true }] }
  - setWeight: 100
```

The `ClusterAnalysisTemplate`s (`deploy/charts/concord-platform`) query VictoriaMetrics for the canary pods only (pod name prefix and `rollouts-pod-template-hash`): error rate at most `rollout.analysis.maxErrorRate` and p99 latency at most `rollout.analysis.maxP99` (in the metric's unit). Each chart names its metrics and filters:

| Chart | Requests and latency | Errors | p99 limit |
| :--- | :--- | :--- | :--- |
| concord-core | `rpc_server_call_duration_seconds` (otelconnect), without `DeliveryService`, `DeliveryEventService` and the streaming `SubmitMessage` in the latency | `rpc_response_status_code` UNKNOWN, INTERNAL, UNAVAILABLE, DATA_LOSS | 250 ms |
| concord-api | `http_server_request_duration_seconds` | `http_response_status_code` 5xx | 0.5 s |
| concord-mcp | `http_server_request_duration_seconds`, latency of POSTs only (a GET on `/mcp` is a stream) | 5xx | 2.5 s |
| concord-smtp | `concord_smtp_messages_total`, `concord_smtp_data_duration_seconds` | `code_class="4xx"` (2%) | 5 s |

**No data never passes.** A query without series, or a window without requests (NaN), meets neither the success nor the failure condition: the measurement is Inconclusive, and more than `analysis.inconclusiveLimit` (1) of them pause the Rollout for a person to promote or abort. The HTTP and RPC server metrics arrive with the server telemetry change; until then staging and prod canaries pause at their first analysis, and dev runs without analysis (a 2 min pause at 5%).
A failed analysis aborts and rolls back automatically, and the release PR is annotated.
KumoMTA and Stalwart use `OnDelete` StatefulSet updates, meant to be rolled one node at a time after the node is **drained** (KumoMTA: suspend the ready queue and let the spool flush; Stalwart: remove from MX rotation via weight). `concordctl ops roll`, the Job that would do it, does not exist yet; [OPERATIONS.md, "Rolling KumoMTA"](./OPERATIONS.md#rolling-kumomta) states the procedure that works today and the gap.

## 7. Mail nodes (special requirements)

- Mail nodes are Hetzner Cloud dedicated-vCPU servers. Outbound TCP 25 needs the account-level unblock ([ADR-029](./adr/ADR-029-hetzner-cloud-hosting.md)). Each pool address is a **Floating IPv4** with reverse DNS set by OpenTofu (`hcloud_rdns`), attached to a mail node and configured on its interface by the Talos machine config.
- `hostNetwork: true` and the pod binds to explicit IPs, so egress IP = pool IP = PTR = EHLO name.
- Stalwart is `deploy/charts/stalwart` ([INBOX.md](./INBOX.md#stalwart-in-the-cluster)): a StatefulSet with `hostNetwork`, one pod per mail node, `OnDelete` updates. Its management and metrics listeners bind to the node's private address; Cilium's NetworkPolicy does not select `hostNetwork` pods without the host firewall, so the Hetzner firewall is what closes the other ports on the public addresses.
- KumoMTA is `deploy/charts/kumomta`: a StatefulSet with `hostNetwork`, one pod per mail node (required node affinity to the `mail` pool, the `concord.io/mail` taint tolerated, required anti-affinity), `OnDelete` updates, a PodDisruptionBudget (one unavailable) and a digest-pinned image. Its policy is `deploy/kumomta` itself (`init.lua` and `shaping.toml` are linked into the chart, so the compose stack and the cluster run the same files); the egress sources of each node are generated from the environment's inventory (`deploy/gitops/envs/<env>/kumomta-egress.values.yaml`, kept equal by a test, keyed by the Kubernetes node name `<cluster>-<node key>`, e.g. `concord-prod-mx1`, which is what a pod reads as `KUMO_NODE_NAME`). **KumoMTA is switched off in staging and prod** (`enabled.kumomta: false` in `apps.yaml`) until a local-disk StorageClass and injection routed by pool exist (below and [OPERATIONS.md, "Rolling KumoMTA"](./OPERATIONS.md#rolling-kumomta)); `scripts/helm-lint.sh` still renders and validates the chart with each environment's values meanwhile. The injection API binds the node's private address over TLS (certificate of the internal CA for `kumomta.concord-mail.svc`) and needs the bearer token from OpenBao (`concord/shared/kumomta`: `inject_token` and `hook_secret`, the same path the core and the worker read). KumoMTA never signs, so no DKIM key is mounted: the core signs ([DELIVERABILITY.md §4.5](./DELIVERABILITY.md#45-delivery-through-kumomta-and-asynchronous-results)). The Istio mesh does not enrol `concord-mail`, so there is no AuthorizationPolicy; the NetworkPolicy states the intent (Cilium does not select `hostNetwork` pods without its host firewall), and what holds is the private bind address, the Hetzner firewall that opens no port 8000, and the token.
- Unbound is `deploy/charts/unbound` in the `platform` namespace: a validating DNSSEC resolver (two pods across zones, non-root, read-only root filesystem), cluster-internal only. Its Service address is pinned (`network.resolverClusterIP` of `apps.yaml`, inside `network.serviceCIDR`) because KumoMTA takes a resolver address, not a name; the same address is the core's `CONCORD_RESOLVER_SERVER` and KumoMTA's `KUMO_RESOLVER_SERVERS`, and `scripts/helm-lint.sh` fails when they differ. It answers only the pod network and the nodes subnet and refuses everyone else. Dev runs neither Unbound nor KumoMTA (it delivers through Mailpit).
- Local-disk `PersistentVolume` for the KumoMTA spool and Stalwart cache. These are never on Hetzner Volumes (network storage). The KumoMTA chart refuses to render with per-node egress sources and no `persistence.storageClassName`, so the spool can never fall back to a default class that later turns out to be network storage; the environments name `local-path`. **No local-disk StorageClass or provisioner is declared in `deploy/gitops/platform` yet**, so until one is, the claims would stay `Pending`; that is one of the two reasons KumoMTA is switched off (a gap shared with Stalwart, whose chart still asks for the default class).
- Node firewall (Hetzner Cloud Firewall + Cilium host policies): inbound only 25/465/587/993/995 plus mesh; egress 25 allowed only from the KumoMTA pod identity.

### Hetzner layout

| Item | Choice |
| :--- | :--- |
| Locations | `fsn1`, `nbg1`, `hel1` (network zone `eu-central`), one private Network; these are the three "zones" used by topology spread |
| Quorums | One member per location for the control plane, NATS, OpenBao, and Valkey sentinels |
| PostgreSQL | Primary and synchronous standby in the two German locations; asynchronous replica in Helsinki |
| Node storage | Local server disk via a local-volume provisioner for databases, queues, and spools; `hcloud-csi` Volumes for SeaweedFS and observability stores |
| Ingress | Hetzner Load Balancers (TCP + PROXY protocol) for 443, 465, and 587, created by OpenTofu (`deploy/infra/modules/load-balancers`, targets: nodes labelled `ingress=true` on NodePorts 30443, 30465 and 30587 over the private Network) so their addresses survive a cluster rebuild; MX, IMAP, and POP3 directly on mail-node addresses. The HTTPS ingress reads the PROXY header and passes the client address to `concord-api` in `X-Forwarded-For`; `concord-api` believes it only from the addresses in `CONCORD_TRUSTED_PROXIES` (required in production). `concord-smtp` reads the PROXY header itself, only from the addresses in `CONCORD_SMTP_PROXY_TRUSTED_CIDRS` ([SMTP.md §8](./SMTP.md#8-client-addresses-behind-the-load-balancer-proxy-protocol)); set it to the balancer's private address (not the node range) together with enabling the PROXY protocol on the 465 and 587 services |
| CNI | Cilium, tunnel mode over the private Network, WireGuard on |
| Talos image | Hetzner's public Talos ISO or an Image Factory snapshot, pinned by schematic ID in `deploy/infra` |
| Egress | IPv4 only in v1; Floating IPs survive node replacement |
| Second provider | Off-site backups, secondary MX, standby OpenBao, warm egress addresses. Nothing else |

### Infrastructure as code (`deploy/infra`)

| Path | Contents |
| :--- | :--- |
| `modules/network` | The private Network and the nodes' subnet in `eu-central` |
| `modules/firewall` | Hetzner Cloud Firewalls by label: every node allows inbound only ICMP and, from `admin_cidrs`, the Talos (50000) and Kubernetes (6443) APIs; outbound only DNS, NTP, HTTP(S) and ICMP. The `mail` firewall adds inbound 25/465/587/993/995 and is the only place outbound 25 is allowed |
| `modules/cluster` | Talos servers (three control planes, one per location, enforced by variable validation; workers; mail nodes tainted `concord.io/mail=true:NoSchedule`), spread placement groups, a private load balancer for the Kubernetes API, configuration applied over the Talos API and etcd bootstrap |
| `modules/mail` | One Floating IPv4 per egress hostname of the inventory, assigned to a mail node and configured on its interface by a Talos patch; `hcloud_rdns` PTR = hostname = EHLO; PTR `<node>.<zone>` for each mail node |
| `modules/load-balancers` | HTTPS and submission load balancers (PTR `smtp.<zone>` for submission) |
| `modules/object-storage` | A versioned bucket with lifecycle rules (old versions expire, incomplete uploads after 7 days, optional object lock) |
| `modules/openbao-transit` | The core's key encryption key: the `transit` mount, the non-exportable, non-deletable AES-256-GCM key `concord-kek` (rotated every 90 days), the policy `concord-core-keys` (encrypt and decrypt with that key only) and the Kubernetes auth role `concord-core`. Applied with the day-0 module against the environment's OpenBao |
| `modules/ci-trust` | OpenBao JWT auth for GitHub Actions: one role per GitHub environment, bound to this repository and that environment, 15-minute tokens that read only `kv/ci/<environment>` |
| `envs/staging`, `envs/prod` | The environments (S3 backend in the state bucket with native locking). `egress.auto.tfvars.json` names the inventory and the reserved hostnames |
| `bootstrap` | The state bucket and the CI trust, applied once from a laptop ([bootstrap runbook](./runbooks/bootstrap.md)) |

- **Talos secrets.** The `talosctl gen secrets` bundle is `envs/<env>/talos-secrets.sops.yaml`, encrypted with SOPS to the age keys in `.sops.yaml`. OpenTofu reads it only as an ephemeral resource; the machine configurations and the client certificate are ephemeral too and reach the nodes through write-only attributes, so neither the state nor the Hetzner API (no `user_data`) holds a secret. New servers boot the pinned Talos snapshot (label `talos-schematic`) into maintenance mode and receive their configuration from the apply, which therefore runs on a runner inside `admin_cidrs` (`vars.INFRA_RUNNER`).
- **Egress addresses.** Hetzner chooses Floating IP addresses, so a new one is allocated first through `egress_reserved` and enters the inventory only with its allocated address; an inventory address that differs from the allocation fails the plan.
- **Checks.** `make infra-check` (preflight, and the `check` job of `infra.yml`): `tofu fmt`, `tofu validate` of every root without a backend and with read-only lock files, `tofu test` of the modules with mocked providers, tflint and a trivy misconfiguration scan, all at the versions pinned in `scripts/hooks/tool.sh`.
- **Not in code yet:** the seal OpenBao server, the Talos image upload, `deploy/infra/github` and `deploy/infra/oncall` (see [OPERATIONS.md](./OPERATIONS.md)).

## 8. Secrets

- Nothing secret lives in Git except SOPS + age encrypted bootstrap values (`.sops.yaml`; `scripts/check-sops-encrypted.sh` refuses plaintext in pre-commit and preflight, and gitleaks has rules for DNSControl credentials, Talos bootstrap tokens and base64 PEM keys).
- Every Kubernetes Secret a Concord pod reads is an `ExternalSecret` (`external-secrets.io/v1`) against the `openbao` `ClusterSecretStore` (KV v2 mount `kv`, Kubernetes auth role `external-secrets`). Paths are `concord/<service>/<name>`; tokens shared between the core and its callers live once under `concord/shared/service-tokens`. Charts refuse secret-looking variables in plain `env`.
- Service tokens, keyrings and connection URLs reach the pods as environment variables (`secretKeyRef`); NATS credentials and TLS keys as files (mode 0440). Rotating a value in OpenBao updates the Secret within the refresh interval; bump `secretsRevision` in the chart's environment values to roll the pods (docs/OPERATIONS.md).
- Stripe: `concord/shared/stripe` (`api_key`, a restricted key, and `webhook_secret`, which may hold several comma-separated secrets during a rotation) feeds the `concord-core-stripe` ExternalSecret and `CONCORD_STRIPE_API_KEY` / `CONCORD_STRIPE_WEBHOOK_SECRET` of the core. The chart renders the ExternalSecret and the variables only when `env.CONCORD_BILLING_DRIVER` is `stripe` (`scripts/helm-lint.sh` checks it for every environment), so the path must exist in OpenBao before an environment switches the driver on, and not before. The driver is off until `CONCORD_BILLING_DRIVER=stripe` is set (off in dev; not set in staging or prod until the Price IDs in `plans.yaml` are) and the webhook is served by the edge role on the unsubscribe host ([OPERATIONS.md](./OPERATIONS.md#stripe-webhook-secret-rotation)).
- Internal TLS (PostgreSQL, Valkey, NATS) is issued by the `concord-internal` CA ClusterIssuer; trust-manager publishes the CA as the `concord-internal-ca` ConfigMap, mounted into every pod and added to `SSL_CERT_DIR`.
- OpenBao can issue dynamic PostgreSQL credentials (24 h TTL), but the services read their URL once at start. Until they reload it, the URLs are static KV values rotated as above. The key encryption key is not a KV value: it lives in OpenBao Transit (`CONCORD_KEYS_DRIVER=transit`), and the core logs in with its Kubernetes service account (a token projected for the `openbao` audience), so no OpenBao token is stored in a Secret. The mount, key, policy and auth role are `deploy/infra/modules/openbao-transit` ([OPERATIONS.md](./OPERATIONS.md#key-encryption-keys-openbao-transit)).
- CI uses **GitHub OIDC** for GHCR, cosign, cloud, and OpenTofu state, so there are no long-lived cloud keys in GitHub. Hetzner and the DNS provider have no workload identity, so `infra.yml` and `dns.yml` exchange the OIDC token for a 15-minute OpenBao token (`deploy/infra/modules/ci-trust`) that reads their API tokens; those are rotated in OpenBao.

### Ingress

Traefik terminates HTTPS behind the ingress load balancer of `deploy/infra` (NodePorts 30080 and 30443, `externalTrafficPolicy: Local`, PROXY protocol trusted from exactly the balancer's private address, `apps.yaml` `network.loadBalancers.ingress`). Each chart's Ingress gets a cert-manager `Certificate` per host (ACME HTTP-01, `letsencrypt`) and a Traefik `Middleware` with a per-client rate limit and a request-body limit:

| Host | Paths | Service | Limit |
| :--- | :--- | :--- | :--- |
| `api.<domain>` | `/` | concord-api | 50 req/s, burst 100, 2 MiB body |
| `console.<domain>` | `/console/v1`, `/oauth`, `/.well-known/oauth-authorization-server` | concord-api | as above |
| `mcp.<domain>` | `/mcp`, `/.well-known/oauth-protected-resource`, `/v1/tools` | concord-mcp | streaming, no buffering |
| `unsub.<domain>`, `edge.hosts.mtaSTS` | `/` | concord-api-edge | 20 req/s, burst 40, 64 KiB body |

The submission listener (`concord-smtp`) is a `NodePort` Service (30465, 30587) with `externalTrafficPolicy: Local` behind the submission load balancer; `CONCORD_SMTP_PROXY_TRUSTED_CIDRS` and its NetworkPolicy's only ingress peer are the balancer's private address as a `/32` (`network.loadBalancers.submission`), never the node range. Its certificate uses ACME DNS-01 (`letsencrypt-dns01`).

`deploy/gitops/envs/<env>/apps.yaml` `network` is the single source of address-based rules: the nodes subnet (KumoMTA's hostNetwork pods: the core's egress to port 8000 and the worker's ingress from the log hook), the pod CIDR (`CONCORD_TRUSTED_PROXIES` of concord-api and the edge: Traefik's pods), the Service CIDR and the pinned Unbound address inside it, and the two balancers' private addresses. `scripts/helm-lint.sh` compares them with `deploy/infra` (nodes subnet, NodePorts; the balancers' addresses once `deploy/infra` pins them with `hcloud_load_balancer_network.ip`, which it does not yet).

### Checks before merge

- `scripts/helm-lint.sh` (`make helm-check`, preflight and CI): lints and renders every chart with its defaults and `ci/` values, then renders every environment exactly as Argo CD does (the app of apps, then each Concord chart with its `valueFiles` and `valuesObject`). Every manifest passes `kubeconform -strict` against Kubernetes 1.34 and a CRD catalog pinned by commit; every pod template passes the Kyverno policies in `deploy/policies`; OAuth, unsubscribe URL, `CONCORD_ENV` and the PROXY peers must agree across charts; the egress inventory equals the one `deploy/infra` allocates; the observability kustomization builds and validates, its probes target the environment's hosts, every committed dashboard has its ConfigMap, the blackbox modules match `probes.yaml`, and the agent's config validates with its TLS overlay (`otelcol validate`); every platform chart is pinned to one exact version with its values file (`scripts/check-chart-pins.sh`). Every upstream platform chart is rendered too (from its repository, at its pinned version, with the environment's values), and every in-cluster address anything in the environment names (collector exporters, analysis templates, KEDA triggers, Grafana datasources, vmalert's notifiers, S3 endpoints, probes) must be a Service some chart or operator object of that environment renders, on a port it serves (`scripts/check-endpoints.sh`; Services still to come are listed with a reason in `scripts/endpoint-allowlist.txt`, and an entry no longer needed fails). Alertmanager's rendered configuration passes `amtool check-config`, routes the Watchdog, P1, P2 and P3 to their receivers, and reads receiver files only from keys of mounted ExternalSecrets (`scripts/check-alertmanager.sh`).
- `scripts/check-env-wiring.sh` (`make env-wiring`, preflight and CI): every environment variable a binary reads (`env:"…"` tags and `os.Getenv` in the packages it links) is set or documented in its chart's values, and every `CONCORD_*` key a chart sets is read. Binaries without a chart yet are listed in `scripts/env-wiring-allowlist.txt` with a reason.

## 9. Sizing tiers

See [ARCHITECTURE.md §8](../ARCHITECTURE.md#8-reference-infrastructure-sizing-tiers). Tier S runs on **3 Talos nodes** (control plane + workloads, `data` and `app` co-located) plus **2 mail nodes**.

## 10. Rollback

- Application: revert the digest bump PR (or let Argo Rollouts abort the canary automatically).
- Schema: never roll back destructively; the expand/contract design means release N-1 runs on schema N.
- DNS: `git revert` the DNSControl change, and `dns.yml` pushes it.

Incident handling, on-call, upgrades, and disaster recovery are covered in [OPERATIONS.md](./OPERATIONS.md).
