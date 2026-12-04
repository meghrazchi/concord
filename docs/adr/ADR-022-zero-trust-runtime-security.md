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
