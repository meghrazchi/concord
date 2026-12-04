# ADR-029: Hetzner Cloud as the Hosting Provider

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-017, ADR-025, ADR-028

## Context

The owner has chosen **Hetzner Cloud servers (VPS)** to run Concord. This fits the self-managed decision ([ADR-028](./ADR-028-self-managed-infrastructure.md)): plain servers, private networking, an API with an OpenTofu provider, reverse DNS under our control, EU data location, and an official Talos Linux installation path. It also brings three constraints that shape the design:

1. **Outbound ports 25 and 465 are blocked by default** on Hetzner Cloud. Unblocking is a per-account limit request that can be made only after the account is a month old and the first invoice is paid, and it is decided case by case.
2. **Shared IP reputation.** Hetzner address space is used by many senders. Microsoft consumer mailboxes (Outlook.com, Hotmail) have blocked Hetzner addresses at times, and some blocklists (for example UCEPROTECT Level 3) list a provider's whole network regardless of an individual sender's behaviour.
3. **No contiguous IP blocks on Cloud.** Addresses are individual Primary IPs and Floating IPs, not a subnet that we own.

Facts about Hetzner in this ADR were checked against Hetzner's and Talos' documentation in December 2026. Hetzner changes limits, server types, and prices; `docs/runbooks/bootstrap.md` requires re-checking them at bootstrap.

## Decision

### Topology

1. **One Hetzner network zone, `eu-central`, with its three locations as our three zones:** Falkenstein (`fsn1`), Nuremberg (`nbg1`), Helsinki (`hel1`). One private Network spans them. Customer data stays in Germany and Finland.
2. **Quorum placement.** Every three-member system (Kubernetes control plane, NATS, OpenBao, Valkey sentinels) has one member per location. Falkenstein and Nuremberg are close; Helsinki is roughly 20–30 ms away. PostgreSQL therefore keeps its **synchronous standby in the other German location** and an asynchronous replica in Helsinki, so the send path does not pay the Helsinki round trip. Losing any one location leaves a majority.
3. **Server classes.** Dedicated-vCPU servers for data and mail nodes (PostgreSQL, NATS, Valkey, SeaweedFS, KumoMTA, Stalwart); shared-vCPU servers are acceptable for stateless Go services. Exact types are parameters in `deploy/infra` and are chosen from the current catalogue at bootstrap.
4. **Kubernetes:** Talos Linux installed from the Hetzner-published Talos ISO or a snapshot built from the Talos Image Factory, pinned by schematic. `hcloud-cloud-controller-manager` provides node lifecycle and load balancers. Cilium runs in tunnel mode over the private Network with WireGuard encryption, because Hetzner does not encrypt private Network traffic.

### Storage

- **Local server disks** (through a local-volume provisioner) for PostgreSQL, NATS, Valkey, the KumoMTA spool, and Stalwart caches. Each of these replicates at the application level, so a lost server is rebuilt from its peers.
- **Hetzner Volumes** (`hcloud-csi`) only where capacity must grow independently of the server: SeaweedFS volume servers and observability stores.
- A server's local disk size is fixed by its type. When PostgreSQL or blob storage outgrows the largest suitable Cloud server, those node pools move to Hetzner dedicated servers attached to the same private Network by vSwitch (available in `eu-central`). This is the Tier L path in [ARCHITECTURE.md §8](../../ARCHITECTURE.md#8-reference-infrastructure-sizing-tiers).

### Addresses and mail

- **Egress pool addresses are Floating IPv4s**, one per `egress_ips` row, each with reverse DNS set through the `hcloud_rdns` resource. Floating IPs outlive servers, so replacing a mail node does not change an address or its reputation. KumoMTA binds each address explicitly.
- **Inbound** (`mx1`, `mx2`, `imap`, `pop`) uses the mail nodes' own addresses with `hostNetwork`, so Stalwart sees real client addresses.
- **HTTP and SMTP submission ingress** uses Hetzner Load Balancers in TCP mode with PROXY protocol, created by the cloud controller. This is the one provider-managed network component we accept; it holds no state and no data.
- **IPv4-only egress in v1.** Receivers judge IPv6 senders more strictly, and each address family needs its own warmup. Inbound and web endpoints are dual-stack.
- **Hetzner Cloud Firewalls** (as code) enforce the same port rules as the Cilium host policies, as a second layer outside the node.

### Port 25 and reputation

- The Hetzner account is created at project start so that the one-month and first-invoice conditions are met before Phase 2 needs outbound mail. The unblock request states the use case, the abuse controls, and the abuse contact.
- Until the unblock is granted, development and staging send only to the Mailpit sink, which needs no outbound port 25.
- Every new Floating IP is checked against blocklists and with a seed send to Outlook.com **before** it is added to a pool. An address that is blocked at Microsoft on arrival is released and replaced, or delisted through Microsoft's sender support, before warmup starts.
- **UCEPROTECT Level 3 and other whole-network listings are recorded but never page** and never drain an address, because nothing we do can clear them. Level 1 listings and the major lists (Spamhaus, Barracuda, SpamCop) are acted on as before.
- **Fallback for egress.** If the unblock is refused or withdrawn, or Hetzner address reputation makes inbox placement at a major provider unachievable, only the KumoMTA egress nodes move to the second provider. Everything else stays. The pre-warmed addresses at the second provider ([ADR-025](./ADR-025-backup-disaster-recovery-and-region-strategy.md)) exist for this case as well as for disaster recovery.

### Disaster recovery on Hetzner

The loss of one location is absorbed by the three-location layout. "Region loss" in ADR-025 now means the loss of `eu-central` as a whole **or of the Hetzner account**. For that case a **second provider** holds the off-site backups, the secondary MX, the standby OpenBao, and the small set of warm egress addresses. No other workload runs there.

## Alternatives Considered

- **Hetzner dedicated (Robot) servers from the start:** more disk and stable hardware, and port 25 can be self-unblocked after the same waiting period. Slower to provision and replace, and less suited to GitOps-style node replacement. Kept as the growth path for data nodes.
- **A provider that sells dedicated IP subnets with clean history:** better for reputation, usually at several times the cost. Kept as the egress fallback.
- **Relaying outbound mail through a third-party SMTP service:** removes the reputation work, and contradicts the purpose of the product.
- **Hetzner locations outside Europe as the DR site:** same account and provider risk, and moves customer data out of the EU.

## Consequences

- **Positive:** low cost per node, EU data location with a standard processing agreement, full API automation, three locations in one private network.
- **Negative / Mitigations:**
  - Outbound mail depends on an approval we do not control (account opened early; egress fallback at the second provider).
  - Shared address reputation, particularly at Microsoft (pre-acceptance checks, SNDS and JMRP registration, strict abuse controls, fallback).
  - No owned subnet, so reputation is per address only (Floating IPs kept for the long term and never released while healthy).
  - Local disks are lost with the server (application-level replication plus tested restores).
  - Default account limits on servers, addresses, and volumes are low (limit increases requested at bootstrap and reviewed with capacity).

## Verification

- `infra.yml` plans only `hcloud` resources for the primary site; a `tflint` rule rejects server placement that puts two members of a quorum in one location.
- The `deliverability.yml` checks include a Microsoft seed mailbox per pool, and FCrDNS for every Floating IP.
- `make launch-check` asserts that the port 25 unblock is in effect by connecting outbound from each KumoMTA node.
