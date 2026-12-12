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
- `concord-dns` and `concord-scheduler` are listed in decision 2 but make no core calls today, so they have no allow-list entry; a workload that starts calling the core adds its service account to the table and to the `AuthorizationPolicy`.
