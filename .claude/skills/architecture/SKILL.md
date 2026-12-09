---
name: architecture
description: Modular ports-and-adapters architecture for Concord — where code goes, how the Mail Core depends only on interfaces, how drivers are registered and selected by configuration so any part (store, queue, cache, keys, scanner, transport, DNS provider) can be replaced without touching the domain. Use when adding a package, a dependency on infrastructure, a new driver, or when reviewing whether a change keeps parts replaceable.
---

# Concord architecture: replaceable parts

Concord is built so that **every infrastructure part can be swapped by configuration**, and every protocol is a thin adapter over one Mail Core. Read [ADR-013](../../../docs/adr/ADR-013-separated-mail-core-and-api-first-contracts.md) first.

## Bounded contexts (domain-driven design)

The Mail Core is organized by **bounded context** ([ADR-032](../../../docs/adr/ADR-032-domain-driven-design-bounded-contexts.md)). New code goes into the context that owns the capability; existing packages move there one context at a time (the ADR's migration plan).

| Context | Folder | Owns |
| :--- | :--- | :--- |
| Shared kernel | `internal/core/kernel` | identifiers, errors, paging, principal, idempotency, `Transactor`, `IDGenerator` |
| Access | `internal/core/access` | organizations, members, users, sessions, credentials, OAuth grants |
| Sending domains | `internal/core/domains` | domains, verification, DKIM, DNS plans and providers, resolvers |
| Sending | `internal/core/sending` | messages, policy gates, outbox, dispatch, delivery, bounces, unsubscribe, scanning |
| Reputation | `internal/core/reputation` | breakers, warmup, feedback, suppressions, rate limits |
| Inbox | `internal/core/inbox` | inbound domains, mailboxes, aliases, inbound routes |
| Webhooks | `internal/core/webhooks` | endpoints, events, deliveries, signing |
| Governance | `internal/core/governance` | audit, retention, usage |

Inside a context:

```text
internal/core/<context>/
  doc.go              purpose and glossary (the ubiquitous language)
  <aggregate>/        <aggregate>.go (entity, value objects, invariants; no I/O),
                      service.go (use cases), ports.go (what it needs), events.go
  adapter/memory/     in-memory adapters; adapter/postgres/, adapter/<tech>/
  <context>test/      contract suites and fakes
```

Rules: domain code imports only the standard library and `kernel`; use cases import their own domain, ports and `kernel`; contexts reach each other only through ports they define or domain events, never another context's internals or adapters; one aggregate changes per transaction; invariants live on the aggregate (it cannot be built invalid); names come from the context glossary and the [naming skill](../naming/SKILL.md).

## Layers and allowed imports

| Layer | Path | May import | Must not import |
| :--- | :--- | :--- | :--- |
| Domain model | `internal/core/model` | stdlib only | anything else in the repo |
| Ports (interfaces the core needs) | `internal/core/ports` | `model`, stdlib | adapters, drivers, `gen/` |
| Use cases | `internal/core/{tenancy,credential,domain,suppression,message,policy}` | `model`, `ports`, `internal/platform/{crypto,clock}` | drivers, `gen/`, `net/http`, SQL |
| RPC handlers | `internal/core/rpc` | use cases, `model`, `gen/` | drivers |
| Drivers (port implementations) | `internal/core/store/{memory,postgres}`, `internal/core/dispatch/{inline,...}`, `internal/platform/{ratelimit,bus,keys,...}/<driver>` | `ports`, `model`, their client library | use cases, other drivers |
| Composition root | `internal/core/app` (+ `cmd/core`) | everything in core | — |
| Adapters (other services) | `internal/{api,tools,smtpd,inbox,dnsctl}`, `cmd/*` | `gen/` client, `internal/platform`, `pkg/` | `internal/core/...` (depguard) |
| Public integration kit | `pkg/...` | stdlib, `gen/` types only when unavoidable | `internal/...` |

The dependency direction is always **inward**: adapters → contracts → core use cases → ports ← drivers. A use case never knows which driver is running.

## Ports

- A port is a small Go interface in `internal/core/ports`, named for the capability (`MessageStore`, `Dispatcher`, `KeyManager`, `RateLimiter`, `Scanner`, `Resolver`, `Clock`, `IDGenerator`, `Auditor`).
- Keep each port to what the core needs (interface segregation). Prefer three small interfaces to one `Store` with 40 methods; compose them in a `Repositories` struct.
- Methods take `context.Context` first and return domain types from `model`, never driver types (`pgx.Row`, `*nats.Msg`).
- Errors crossing a port are domain errors (`model.ErrNotFound`, `model.ErrConflict`) or wrapped driver errors. Drivers translate their own errors (for example a unique-violation becomes `model.ErrConflict`).
- Every port has a **contract test suite** in `internal/core/ports/porttest` (or next to the port) that every driver runs. A new driver is done when it passes the suite.

## Drivers and selection

- Each port has at least an in-memory driver (tests, local dev) and the production driver.
- Drivers self-describe with a name (`"memory"`, `"postgres"`, `"nats"`, `"valkey"`, `"local"`, `"openbao"`, `"smtp"`).
- The composition root (`internal/core/app`) reads config (`CONCORD_STORE_DRIVER`, `CONCORD_DISPATCH_DRIVER`, `CONCORD_KEYS_DRIVER`, …), builds drivers through a small `switch` or registry map, and fails fast on an unknown name. No `init()` side-effect registration.
- Adding a driver: implement the port, run the contract suite, add one case in the composition root, document the env vars in `docs/DEVELOPMENT.md`. No change to use cases.

## Adapters

- An adapter translates one protocol (REST, MCP, SMTP, JMAP, DNS, cron) into Mail Core RPCs through the generated ConnectRPC client. It holds **no tenant state and no database credentials**.
- Adapters depend on a narrow interface they define (for example `type coreClient interface { SendMessage(...) }`) that the generated client satisfies, so tests use a fake.
- Shared protocol logic used by more than one adapter (the tool registry used by MCP and REST, problem+json mapping, reason-code tables) lives in its own package (`internal/tools`, `internal/platform/reason`) — never copied.

## Replaceability checklist (review every PR against it)

1. Does a use case import a driver, `gen/`, `net/http`, or SQL? → move it behind a port.
2. Does a driver leak its types through a port? → map to `model` types.
3. Can the part be swapped by changing one env var? If not, the composition root is missing a case.
4. Does the new port have an in-memory driver and a contract test?
5. Is configuration validated at boot with a clear error naming the variable?
6. Is anything wired with globals or `init()`? → pass dependencies explicitly.
