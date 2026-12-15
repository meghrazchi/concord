# ADR-022: Zero-Trust Runtime — Cilium, Istio Ambient mTLS, OpenBao/KMS & External Secrets

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

With the Mail Core as the single policy authority (ADR-013), an attacker who can call the core directly from a compromised pod bypasses edge authentication. Secrets (DKIM KEKs, provider tokens, DB passwords) must never sit in Git or in plain Kubernetes Secrets without rotation.

## Decision

1. **Cilium** CNI (eBPF): default-deny `CiliumNetworkPolicy` per namespace, L7-aware policies for the core's ConnectRPC endpoints, transparent **WireGuard** node-to-node encryption, and **Hubble** flow observability.
2. **Istio ambient mode** (ztunnel, no sidecars): automatic **mTLS with SPIFFE identities** for all in-mesh traffic. `AuthorizationPolicy` allows only the adapter service accounts (`concord-api`, `concord-mcp`, `concord-smtp`, `concord-inbox`, `concord-dns`, `concord-scheduler`, `concord-worker`) to reach `concord-core`. The core additionally checks the caller's SPIFFE ID against a per-RPC allow list (defense in depth). For example, only `concord-worker` may call `RecordDeliveryEvents`.
3. **Secrets:** **OpenBao** (open-source Vault fork) as the root of trust (self-managed; see [ADR-028](./ADR-028-self-managed-infrastructure.md) for the seal design). The **Transit engine/KMS** wraps the envelope-encryption KEKs (ADR-011), and **External Secrets Operator** syncs short-lived DB credentials (OpenBao database engine, 24 h TTL) into pods. Bootstrap secrets in Git are **SOPS + age** encrypted.
4. **Certificates:** **cert-manager** with ACME (Let's Encrypt, DNS-01 via the same DNS provider) for every public hostname, including `mta-sts.*` and SMTP/IMAP endpoints. Expiry is alerted at 14 days.
5. **Runtime detection:** **Tetragon** (eBPF) policies alert on unexpected process execution or network egress from Go pods, which should never spawn processes.

## Alternatives Considered

- **Linkerd:** Lightweight and excellent, but stable release artifacts moved behind a vendor distribution. Istio ambient offers sidecar-less mTLS under CNCF governance.
- **App-level mTLS only:** Possible with Connect plus SPIFFE `go-spiffe`, but every service would reimplement rotation. It is kept as the in-core allow-list check on top of the mesh.
- **Sealed Secrets:** Simple, but no dynamic or short-lived credentials.

## Consequences

- **Positive:** A compromised pod cannot reach the core or data stores outside its allowed paths. Secrets are short-lived and auditable, traffic is encrypted end to end, and runtime anomalies are detected.
- **Negative / Mitigations:** More platform components, all installed and versioned via Argo CD, with a Tier S profile that may run OpenBao in single-node raft mode.

## Addendum (2026-12-12): the core identifies callers with projected service account tokens

Decision 2 says the core checks the caller's SPIFFE ID against a per-RPC allow list. This addendum records how the core learns that identity, because the mesh cannot tell it.

### Why not the mesh

- **ztunnel hides the peer certificate.** In ambient mode ztunnel terminates the HBONE mTLS tunnel and forwards plain traffic to the pod, so the core's listener never sees a client certificate and `go-spiffe` has nothing to read.
- **Waypoint `X-Forwarded-Client-Cert` is not reliable in ambient mode.** A waypoint (Envoy) can add the header, but ambient waypoints are optional, traffic can bypass them, and the header is only as trustworthy as the path that carries it. Building the core's authorization on it would make one misrouted flow a bypass.
- **There is no SPIRE.** Without a workload API the pods have no X.509 SVID of their own to present at the application layer. Adding SPIRE only for this check is a new platform component and a new root of trust for one defense-in-depth layer.

### Decision

The identity is the **Kubernetes service account**, proven by a projected service account token:

- Each adapter pod mounts a `serviceAccountToken` projected volume with audience `concord-core` and a 10-minute lifetime; kubelet rotates it. The audience means a token cannot be replayed at any other service.
- Every core call carries it in its own header, `Concord-Workload-Token`. Tenant credentials keep using `Authorization`.
- The core verifies it offline: the signature against the cluster's JWKS (read through the API server's OIDC discovery, cached, refreshed on an unknown `kid` at most once every 30 seconds), `iss`, `aud` (`concord-core`), `exp` and `nbf` (30 seconds of skew), and the `kubernetes.io` claims (namespace and service account name, which must agree with `sub`). Only RS256, ES256 and ES384 are accepted.
- It maps the token to `spiffe://<trust domain>/ns/<namespace>/sa/<service account>`, with the trust domain from `CONCORD_WORKLOAD_TRUST_DOMAIN` (default `cluster.local`), the same string the Istio `AuthorizationPolicy` principals use.
- One ConnectRPC interceptor on every core handler checks the allow-list table (`internal/core/workloadid/allowlist.go`, procedure to workloads). No or an invalid token is `Unauthenticated`; a valid token of a workload the procedure does not list is `PermissionDenied`.
- `CONCORD_WORKLOAD_IDENTITY` is `off` or `enforce`. Compose and local development run `off`; staging and prod run `enforce`, and the core refuses `off` when `CONCORD_ENV=prod`.

The library is `github.com/golang-jwt/jwt/v5`, already in the module graph and maintained; the JWKS parsing (RSA and EC keys, minimum 2048-bit RSA) is the small part it does not provide.

### Consequences

- The check holds even when a pod skips the mesh. It is independent of Istio, which stays the first layer: the `AuthorizationPolicy` and the core's allow-list name the same service accounts, and a test fails when they differ.
- A token is a bearer credential. Its audience, 10-minute lifetime and pod binding bound a theft, and it is never logged; the metric labels carry the procedure and workload name only.
- The core needs read access to the API server's discovery documents (every service account has it by default) and a NetworkPolicy egress rule to the control plane.
- Service tokens (`CONCORD_WORKER_TOKEN` and the others) stay: both checks must pass, and `DeliveryService` and `DeliveryEventService` additionally require the `concord-worker` identity in enforce mode.
- `concordctl` runs outside the cluster and has no pod token. Staff use the `concord-operator` service account instead: they mint a 10-minute token with `kubectl create token` (RBAC on `serviceaccounts/token` of that one account, rendered by the core chart and bound to the staff group `operatorAccess.staffGroup`) and point `CONCORD_WORKLOAD_TOKEN_FILE` at it. The core allows that identity only the RPCs `concordctl` calls.
- `concord-dns` is listed in decision 2 but makes no core calls today, so it has no allow-list entry; a workload that starts calling the core adds its service account to the table and to the `AuthorizationPolicy`. `concord-scheduler` calls only `SchedulerService` (claim, execute and renew a run under a fencing epoch): it is the single entry of those three procedures and appears in no other row.

## Addendum (2026-12-12): per-domain certificates, the edge obtains them, the core decides

Customer hosts (`mta-sts.`, `links.`, `autoconfig.` and `autodiscover.<domain>`) need a certificate for exactly that name, and the customer's CNAME makes the edge the server. Issuing them by hand does not scale and was the last precondition of self-service tracking.

### Decision

- **The edge obtains and serves them; the core decides.** The edge terminates TLS for customer SNI with its own ACME client (`golang.org/x/crypto/acme`, HTTP-01: the CNAME points at the edge, so no DNS-01 and no DNS credential). Before every order and every handshake it asks the Mail Core (`CertificateService`, ADR-013). The core allows a host only when it is exactly one of the four labels plus a verified domain name (lower case, no wildcard, IP, port or trailing dot, not a public suffix), the domain is verified and may send, its organization is active, the purpose is enabled, and the stored DNS check of that exact CNAME verified. Otherwise it refuses with a fixed reason and deletes any stored certificate of the host.
- **The core never writes Kubernetes objects.** No cert-manager Certificate per customer host: the object count would follow customer count, and the platform's GitOps would have to be written from the core. State lives in one tenant table, `domain_certificates` (row-level security, composite foreign key to the domain, cascade on deletion).
- **Keys are sealed by the core.** The edge generates the key pair, sends chain and key over the workload-authenticated `CertificateService`, and the core seals the key with the KeyManager (ADR-011) under associated data that binds organization and host. Edge replicas keep decrypted certificates in memory only. The `CertificateService` procedures are on the allow-list of `concord-api-edge` and nobody else.
- **The ACME account key is a platform secret** in OpenBao, delivered by ExternalSecrets (never Git). One key for all replicas, which makes HTTP-01 stateless: the key authorization is `token.thumbprint(account key)`, so any replica answers any replica's challenge for a host the core allows, with no shared challenge state.
- **Coordination.** A lease in the table (10 minutes, fenced by lease ID) keeps replicas from ordering the same host; a failure backoff (5 minutes doubling to 24 hours, at least an hour after an ACME rate limit) and the core's own caps (40 per week per registered domain, hashed key, and 150 per 3 hours per account) keep the platform below the CA's limits. Renewal starts 30 days before expiry.
- **Readiness is automatic.** `domains.tracking_certificate_ready` is set when the `links.` certificate is issued and cleared when it is removed or stops being valid. With automation on, `SetDomainTrackingCertificate` refuses; with it off the flag is the staff override as before. Removing the RPC and the column's manual path is a later contract step.

### Topology

Traefik passes TLS for the four customer prefixes through to the edge (`IngressRouteTCP`, `passthrough`), and the platform's own hosts are excluded by name (`platformHosts`), staying on the terminating Ingress with cert-manager. Passthrough hides the client address, so the route sends a PROXY protocol v2 header and the edge's TLS listener requires it (a connection without a valid header is closed); the per-address rate limit then sees clients, not Traefik. A small parser is part of `internal/edgecert`, no new module. HTTP-01 reaches the edge by a separate route for `/.well-known/acme-challenge/` on the plain-HTTP entry point. The edge's NetworkPolicy gains egress to the ACME server only.

### Consequences

- The edge now holds decrypted private keys of customer hosts in memory. A compromised edge pod can use the certificates of hosts it serves, not issue for others: the core, not the edge, authorizes each host, and the table is reached through the core only. Threat model entries T49 to T51.
- Hosts the edge never asks about again are cleaned at the next reconcile of their domain ([OPERATIONS.md](../OPERATIONS.md#edge-certificates)).
- The database function `concord_certificate_work` (owner `concord_platform`) lists work across tenants for the edge; it returns hosts and times only, never keys.
