# ADR-032: Domain-driven design: the Mail Core is organized by bounded context

- **Status:** Accepted
- **Date:** 2026-12-09
- **Deciders:** Platform team

## Context

The Mail Core (`internal/core`, about 65,000 lines) follows ports and adapters (ADR-013), but its folders are organized by technical layer, not by business capability:

- One shared `model` package (25 files) holds the types of every part of the business: organizations, credentials, domains, messages, reputation, inbox, webhooks, usage.
- One `ports` package holds all 33 interfaces the core needs.
- About 40 sibling packages sit side by side under `internal/core`, with no grouping that says which belong together.
- One `store/postgres` package implements the persistence of everything.

A change to one capability (for example the inbox) touches the shared `model`, the shared `ports`, the shared store and a use-case package, and nothing in the folder tree shows where a capability starts and ends. Ownership, review and reasoning about invariants are harder than they need to be, and the shared `model` invites coupling between unrelated parts.

## Decision

The Mail Core is organized by **bounded context**: each business capability owns its model, its ports, its use cases and its adapters in one folder, and speaks the ubiquitous language of that capability. Adapters outside the core (`internal/httpapi`, `internal/smtpd`, `internal/tools`, `internal/inbox`, `cmd/*`) are protocol translators with no domain logic and keep their layout; DDD applies where the domain lives.

### Context map

| Context | Folder | Holds today's packages | Language |
| :--- | :--- | :--- | :--- |
| Shared kernel | `internal/core/kernel` | `model` ids, errors, paging, principal, idempotency, validation; `idgen`; the `Transactor`, `IDGenerator` and `Pinger` ports | identifiers, principal, page, idempotency key |
| Access | `internal/core/access` | `tenancy`, `identity`, `credential`, `oauth` | organization, member, role, user, session, credential, scope, grant |
| Sending domains | `internal/core/domains` | `domain`, `dkim`, `dnsprovider`, `dnszone`, `resolver` | sending domain, verification, DKIM selector, DNS plan, provider connection |
| Sending | `internal/core/sending` | `message`, `policy`, `outbox`, `dispatch`, `delivery`, `deliveryresult`, `transport`, `verp`, `bounce`, `unsubscribe`, `scan`, `contentscore` | message, recipient, policy gate, verdict, outbox entry, delivery attempt, bounce |
| Reputation | `internal/core/reputation` | `reputation`, `repstore`, `feedback`, `suppression`, `ratelimit` | breaker, warmup, complaint, feedback report, suppression, quota |
| Inbox | `internal/core/inbox` | `inbox` | inbound domain, mailbox, alias, inbound route |
| Webhooks | `internal/core/webhooks` | `webhook`, `webhookhttp` | endpoint, event, delivery, signature |
| Governance | `internal/core/governance` | `audit`, `retention`, `usage` | audit event, retention policy, usage record |
| Infrastructure | `internal/core/infra` | `keys`, `blob`, `store` (drivers shared by several contexts) | key, envelope, blob |
| Composition root | `internal/core/app`, `internal/core/rpc` | wiring and the ConnectRPC handlers | |

### Layout of a context

```text
internal/core/<context>/
  doc.go                 the context's purpose and its glossary (ubiquitous language)
  <aggregate>/           one package per aggregate when the context has several
    <aggregate>.go       entity or value objects and their invariants: no I/O, no clock reads
    service.go           use cases (application services) that load, act and save
    ports.go             the repository and gateway interfaces this aggregate needs
    events.go            domain events it publishes, when it publishes any
    <aggregate>_test.go  unit tests of invariants and use cases (in-memory adapters)
  adapter/
    memory/              in-memory implementations of the context's ports
    postgres/            persistence of the context
    <technology>/        other drivers (valkey, nats, libdns, ...)
  <context>test/         contract suites every adapter of the context runs, and fakes
```

A small context with one aggregate puts these files directly in `internal/core/<context>/`.

### Rules

1. **Dependencies point inward.** Domain types and invariants import only the standard library and `kernel`. Use cases import their context's domain and ports and `kernel`. Adapters import the ports they implement. Nothing in a context imports another context's adapters.
2. **Contexts talk through ports or domain events, never through each other's internals.** A context that needs another's data defines the port it needs in its own `ports.go` (for example sending defines `SuppressionChecker`; reputation implements it). Only `kernel` is shared.
3. **Each context owns its model and its ports.** The shared `model` and `ports` packages shrink to the kernel; new types go into the context that owns them.
4. **One aggregate per transaction.** A use case changes one aggregate and records its events; other contexts react through events or the outbox.
5. **Invariants live on the aggregate,** checked in its constructor and methods, not in handlers or adapters. An aggregate cannot be built in an invalid state.
6. **Names come from the context's glossary** (`doc.go`) and follow the naming skill.
7. **Every port has an in-memory adapter and a contract suite** in `<context>test/` that every adapter runs (ADR-013, architecture skill).

### Enforcement

- depguard rules per context: a context may import `kernel` and its own packages; imports of another context's internals or adapters fail lint.
- The architecture and naming skills describe the layout; new code follows it from now on.
- `scripts/check-referenced-paths.sh` and the coverage gates move with the packages.

### Migration

The move is mechanical and done one context at a time, each in its own pull request that keeps the build, lint and every test green, without behaviour changes:

1. Create `kernel` and move the shared types and ports into it (the only change that touches every context).
2. For each context, in dependency order (governance, access, domains, reputation, sending, inbox, webhooks): move its packages under the context folder, move its types out of `model` and its interfaces out of `ports`, move its in-memory and other drivers under `adapter/`, add `doc.go` with the glossary, fix names (naming skill) and close test gaps (testing skill) in the moved code.
3. Split `store/postgres` into per-context `adapter/postgres` packages with one sqlc configuration each; the migrations stay in one ordered directory, because the database is one.
4. Add the depguard context rules once every context has moved.

The public contracts do not change: proto messages, REST paths, environment variables, metrics and SQL schemas stay as they are.

## Alternatives Considered

- **Keep the technical layers (`model`, `ports`, use cases, drivers):** simple to navigate for a small core, but at 65,000 lines the shared model couples unrelated capabilities and hides ownership.
- **Split each context into its own service:** strong isolation, but the core is one transactional owner of tenant state (ADR-013); distributed transactions and more deployables would cost more than they give at this size. Bounded contexts inside one module keep that option open.
- **Strict four-layer folders inside every context (`domain/`, `application/`, `infrastructure/`, `interfaces/`):** clear but verbose for small contexts; per-aggregate packages with the same dependency rules give the same separation with less nesting.

## Consequences

- **Positive:** a capability is found, owned and reviewed in one folder; invariants sit with the aggregate; contexts can only couple through declared ports; a context could become its own service later without a rewrite.
- **Negative / Mitigations:** a large one-time move touches most import paths. It is done context by context, each pull request mechanical and green, after the 0.4.0 release, with names and tests fixed in the same pass so files are not edited twice.

## Verification

- Build, lint (with the per-context depguard rules) and every test pass after each migration step.
- No file under `internal/core` outside `kernel` imports another context's internal packages.
- The shared `model` and `ports` packages are gone (only `kernel` remains shared).
