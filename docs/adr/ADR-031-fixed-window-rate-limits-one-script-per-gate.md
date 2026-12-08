# ADR-031: Fixed-Window Rate Limits, One Valkey Script per Policy Gate

- **Status:** Accepted
- **Date:** 2026-12-05
- **Deciders:** Concord core team
- **Amends:** ADR-004 (rate-limit algorithm), ADR-010 (single-round-trip L2 gate, for now)

## Context

ADR-004 says Valkey powers "token-bucket rate limits". ADR-010 and ARCHITECTURE §4.1 describe one `EVALSHA` script that does idempotency, sliding-window rate limiting, breaker state and suppression lookup in a single round trip.

The first Valkey driver of `ports.RateLimiter` (`internal/core/ratelimit/valkey`) implements the port as it exists today:

- The port promises "N per hour or day" with a `ResetAt` that callers return as `RateLimit-Reset` and `Retry-After`. `porttest.RunRateLimiterSuite` checks that the window does not slide, and the memory driver behaves the same way.
- The policy engine (`internal/core/policy`) checks each limit in its own gate: `MCPBudget`, `Probation`, `HourlyRate` and `DailyQuota`. Each gate calls `Allow` once. Idempotency and suppression are not in Valkey yet.

## Decision

1. **Fixed windows.** Each limit is a fixed window, stored as a hash `{r: reset ms, u: units used}` under `rl:<key>`. Its TTL ends at the reset. One atomic Lua script reads, decides and consumes. A refused call writes nothing.
2. **One script per gate.** A send runs up to four sequential `Allow` calls, one per gate. Each is bounded by `CONCORD_VALKEY_TIMEOUT` and fails closed.
3. **No rollback across gates.** Units consumed by an earlier gate stay consumed when a later gate refuses or Valkey fails. A script that times out on the client may still have run on the server. Both errors over-count, which fails closed.
4. **Single primary endpoint.** The driver connects to one fixed address. Sentinel, Cluster and extra addresses are refused at configuration time.

## Alternatives Considered

- **Sliding window or GCRA now:** this would change the port's contract (`ResetAt` would no longer be a fixed boundary) and both drivers. We defer it until the combined gate (below) is built, so the contract changes only once.
- **One combined script now:** this needs the policy engine to collect every limit before consuming any, and needs idempotency and suppression in Valkey. That is a larger change than the driver. It is tracked as the follow-up below.

## Consequences

- **Positive:** a simple, exact and testable algorithm that matches the port and the memory driver. Idle keys expire by themselves. Every check is one atomic round trip.
- **Negative / Mitigations:**
  - **Boundary bursts.** A tenant can send up to 2× a limit across a window boundary, for example 10k at 10:59:59 and 10k at 11:00:00. The daily quota and the deliverability circuit breakers still bound abuse. Sliding windows come with the combined gate.
  - **Latency.** The worst-case send makes four Valkey round trips instead of one. A send that fails closed waits up to 4 × `CONCORD_VALKEY_TIMEOUT` (400 ms by default) unless the per-pod breaker is already open. The steady-state cost is four sub-millisecond in-cluster round trips.
  - **Over-counting.** Retries of a send that a later gate refused drain earlier windows without sending mail. This fails closed and is accepted for now.
  - **Failover.** A Sentinel or Cluster promotion helps only if `CONCORD_VALKEY_URL` names an endpoint that follows the primary. Until it does, a demoted primary answers `READONLY` and sends are refused (see `docs/runbooks/valkey-failover.md`).
- **Follow-up:** one script that checks every limit and consumes only when all of them allow, as a sliding window, together with the idempotency and suppression checks of ADR-010. Also Sentinel support with TLS and a password on the sentinel connections. When these land, this ADR is superseded.

## Verification

- `porttest.RunRateLimiterSuite` runs against both drivers and checks fixed-window semantics.
- `internal/platform/ratelimit/valkey` tests check atomicity, expiry, the timeout, the breaker and the refused URL parameters; `internal/core/ratelimit/valkey` runs the contract suite and checks that failures are `model.ErrUnavailable` (fail closed). The integration test runs against a real Valkey in CI.

## Amendment 2026-12-08: one limiter for the core and the edge

The limiter (script, lazy connection, call timeout, breaker, URL rules) moved to `internal/platform/ratelimit/valkey`, which imports nothing from the Mail Core. `internal/core/ratelimit/valkey` is now a thin adapter to `ports.RateLimiter` that maps its errors to model errors. The public edge of concord-api uses the platform limiter directly for its per-address limit, so every edge replica shares one counter per client (THREAT_MODEL T28). The edge calls Valkey rather than a core RPC: the counter is not tenant state (ADR-013 keeps tenant state in the core), and a flood at the public edge must cost one Valkey round trip, not a core call. Its fail mode differs from the core's: when Valkey fails, each edge replica falls back to its own token bucket (not fail-open, not fail-closed) and counts it in `concord_edge_ratelimit_fallback_total`. The edge maps its token bucket (rate r, burst b) to a fixed window of b requests per b/r seconds.
