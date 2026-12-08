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
- Signed (cosign keyless), with SBOM (SPDX) and SLSA provenance attestations. Kyverno rejects anything else.

## 4. Kubernetes layout

| Namespace | Contents | Node pool |
| :--- | :--- | :--- |
| `concord` | core, api, mcp, smtp, inbox, dns, scheduler, worker | `app` |
| `concord-mail` | KumoMTA StatefulSet, Stalwart StatefulSet (hostNetwork) | `mail` (tainted `concord.io/mail=true:NoSchedule`) |
| `concord-data` | CloudNativePG, NATS, Valkey, SeaweedFS, Meilisearch, ClamAV | `data` |
| `platform` | Argo CD, cert-manager, ESO, OpenBao, Kyverno, Istio ambient, Unbound | `app` |
| `observability` | OTel Collector, VictoriaMetrics, Loki, Tempo, Pyroscope, Grafana, Alertmanager | `app` |

### Per-service Helm chart defaults (enforced by Kyverno)

```yaml
replicaCount: 3                         # core, api, smtp; 2 for others
securityContext:
  runAsNonRoot: true
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false
  capabilities: { drop: ["ALL"] }
  seccompProfile: { type: RuntimeDefault }
resources:
  requests: { cpu: 100m, memory: 64Mi }
  limits:   { memory: 256Mi }            # no CPU limit (avoid throttling); GOMEMLIMIT = 90% of limit
env:
  - name: GOMEMLIMIT
    valueFrom: { resourceFieldRef: { resource: limits.memory, divisor: "1" } }
probes:
  startup:   /livez   (failureThreshold 30, period 1s)
  liveness:  /livez
  readiness: /readyz  (checks core reachability / DB / NATS as relevant)
terminationGracePeriodSeconds: 45       # drain HTTP, SMTP sessions, NATS consumers
topologySpreadConstraints: zone + hostname, maxSkew 1
podDisruptionBudget: { minAvailable: 2 }
autoscaling:
  hpa: { cpu: 70% }
  keda: { natsJetStream lag: 1000 }     # workers, inbox
```

### Graceful shutdown contract (every Go service)

1. On SIGTERM, `/readyz` returns 503 immediately and the service waits 5 s for endpoint propagation.
2. Stop accepting new connections (HTTP `Shutdown`; SMTP returns `421 4.3.2 shutting down`).
3. Drain in-flight requests and NATS messages (stop fetching, finish, ack), with a 30 s budget.
4. Flush OTel exporters and close pools.

## 5. Database migrations

- `concord-core migrate up` runs as an Argo CD **PreSync** Job with the `concord_migrator` role (credentials from OpenBao via ESO).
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

Argo Rollouts canary for `concord-core`, `concord-api`, `concord-smtp`, `concord-mcp`:

```yaml
steps:
  - setWeight: 5
  - analysis: { templates: [{ templateName: slo-error-rate }, { templateName: slo-latency-p99 }] }
  - setWeight: 25
  - pause: { duration: 10m }
  - analysis: { templates: [{ templateName: slo-error-rate }] }
  - setWeight: 100
```

A failed analysis aborts and rolls back automatically, and the release PR is annotated.
KumoMTA and Stalwart use `OnDelete` StatefulSet updates, rolled one node at a time by a `concordctl ops roll` Job that **drains** the node first (KumoMTA: suspend the ready queue and let the spool flush; Stalwart: remove from MX rotation via weight).

## 7. Mail nodes (special requirements)

- Mail nodes are Hetzner Cloud dedicated-vCPU servers. Outbound TCP 25 needs the account-level unblock ([ADR-029](./adr/ADR-029-hetzner-cloud-hosting.md)). Each pool address is a **Floating IPv4** with reverse DNS set by OpenTofu (`hcloud_rdns`), attached to a mail node and configured on its interface by the Talos machine config.
- `hostNetwork: true` and the pod binds to explicit IPs, so egress IP = pool IP = PTR = EHLO name.
- Local-disk `PersistentVolume` for the KumoMTA spool and Stalwart cache. These are never on Hetzner Volumes (network storage).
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
| `modules/ci-trust` | OpenBao JWT auth for GitHub Actions: one role per GitHub environment, bound to this repository and that environment, 15-minute tokens that read only `kv/ci/<environment>` |
| `envs/staging`, `envs/prod` | The environments (S3 backend in the state bucket with native locking). `egress.auto.tfvars.json` names the inventory and the reserved hostnames |
| `bootstrap` | The state bucket and the CI trust, applied once from a laptop ([bootstrap runbook](./runbooks/bootstrap.md)) |

- **Talos secrets.** The `talosctl gen secrets` bundle is `envs/<env>/talos-secrets.sops.yaml`, encrypted with SOPS to the age keys in `.sops.yaml`. OpenTofu reads it only as an ephemeral resource; the machine configurations and the client certificate are ephemeral too and reach the nodes through write-only attributes, so neither the state nor the Hetzner API (no `user_data`) holds a secret. New servers boot the pinned Talos snapshot (label `talos-schematic`) into maintenance mode and receive their configuration from the apply, which therefore runs on a runner inside `admin_cidrs` (`vars.INFRA_RUNNER`).
- **Egress addresses.** Hetzner chooses Floating IP addresses, so a new one is allocated first through `egress_reserved` and enters the inventory only with its allocated address; an inventory address that differs from the allocation fails the plan.
- **Checks.** `make infra-check` (preflight, and the `check` job of `infra.yml`): `tofu fmt`, `tofu validate` of every root without a backend and with read-only lock files, `tofu test` of the modules with mocked providers, tflint and a trivy misconfiguration scan, all at the versions pinned in `scripts/hooks/tool.sh`.
- **Not in code yet:** the seal OpenBao server, the Talos image upload, `deploy/infra/github` and `deploy/infra/oncall` (see [OPERATIONS.md](./OPERATIONS.md)).

## 8. Secrets

- Nothing secret lives in Git except SOPS + age encrypted bootstrap values (`.sops.yaml`; `scripts/check-sops-encrypted.sh` refuses plaintext in pre-commit and preflight, and gitleaks has rules for DNSControl credentials, Talos bootstrap tokens and base64 PEM keys).
- OpenBao issues dynamic PostgreSQL credentials (24 h TTL), and Transit/KMS wraps KEKs. ESO syncs them to Kubernetes Secrets mounted as files (not env vars) where possible.
- CI uses **GitHub OIDC** for GHCR, cosign, cloud, and OpenTofu state, so there are no long-lived cloud keys in GitHub. Hetzner and the DNS provider have no workload identity, so `infra.yml` and `dns.yml` exchange the OIDC token for a 15-minute OpenBao token (`deploy/infra/modules/ci-trust`) that reads their API tokens; those are rotated in OpenBao.

## 9. Sizing tiers

See [ARCHITECTURE.md §8](../ARCHITECTURE.md#8-reference-infrastructure-sizing-tiers). Tier S runs on **3 Talos nodes** (control plane + workloads, `data` and `app` co-located) plus **2 mail nodes**.

## 10. Rollback

- Application: revert the digest bump PR (or let Argo Rollouts abort the canary automatically).
- Schema: never roll back destructively; the expand/contract design means release N-1 runs on schema N.
- DNS: `git revert` the DNSControl change, and `dns.yml` pushes it.

Incident handling, on-call, upgrades, and disaster recovery are covered in [OPERATIONS.md](./OPERATIONS.md).
