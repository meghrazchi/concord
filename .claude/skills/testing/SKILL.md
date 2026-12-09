---
name: testing
description: How to test Concord code so tests are comprehensive (every edge case: boundaries, invalid input, state transitions, dependency failures, tenancy, concurrency, time), easy to read, meet the coverage gates and catch real bugs — table-driven unit tests, fakes vs mocks, port contract suites, testcontainers integration tests, fuzzing of parsers, golden files, synctest for time, and the coverage thresholds (85% total, 95% for policy, tenancy, credential, crypto, smtpd). Use when writing or reviewing tests, or before declaring any Go change done.
---

# Concord testing rules

Full guide: [docs/TESTING.md](../../../docs/TESTING.md). Coverage config: [`.testcoverage.yml`](../../../.testcoverage.yml).

## Definition of done for any Go change

```bash
go build ./... && go vet ./...
$(go env GOPATH)/bin/golangci-lint run ./...
go test -short -race -shuffle=on -count=1 ./...
go test -short -covermode=atomic -coverpkg=./... -coverprofile=unit.cov ./... && go tool cover -func=unit.cov | tail -1
```

All four must pass. Packages listed in `.testcoverage.yml` overrides need ≥ 95%; every other package ≥ 75%; total ≥ 85%.

## What "comprehensive" means

Every unit under test gets cases for each of these that applies. List them before writing code; a missing category needs a reason.

- **Happy path**, with every observable effect asserted: return value, stored state, emitted event, audit entry, metric, log absence of secrets.
- **Boundaries:** zero, one, many; empty string, empty slice, nil; the exact limit, one below and one above it (sizes, counts, lengths, quotas, timeouts); first and last element.
- **Invalid input:** every validation rule broken once, each with its own case and its own expected reason code or field name; malformed encodings (bad UTF-8, bare LF, oversize headers); values of the wrong kind.
- **State and lifecycle:** each allowed transition and each forbidden one (activate an already active domain, revoke a revoked key); idempotent retries (same key, same result; same key, different body, conflict).
- **Failures of dependencies:** each port returning an error, a timeout or `ErrNotFound`/`ErrConflict`; partial failure in the middle of a multi-step use case and what remains afterwards. A server that is down comes from `internal/platform/testnet` (`DeadAddr`, `DeadURL`, `RefusingHTTPClient`, `UnreachableAddr`), never from closing a server and dialing its old port.
- **Security and tenancy:** another tenant's resource (must look like not found), a missing or insufficient scope, an expired or tampered token, injection attempts in every free-text field.
- **Concurrency:** two callers racing on the same resource (one wins, the other gets a conflict), cancellation of the context mid-way, run under `-race`.
- **Time:** before, at and after every expiry, window edge and schedule boundary, with an injected clock or `testing/synctest`.

## Easy to understand

- **The name says the behaviour:** `TestCredentialIssue_refusesExpiredParent`, or a table case named as a sentence: `"refuses a domain that is already active"`. A reader learns the rule from the test list alone.
- **Arrange, act, assert** in that order, separated by a blank line; one behaviour per test or per table case.
- **Show the inputs that matter and hide the rest** behind builders with defaults (`newMessage(withRecipients(...))`), so each case states only what differs.
- **Expected values are literal** in the test (`"QUOTA_EXCEEDED"`, `3`), not recomputed with the code under test.
- **Failure messages explain:** pass the case name and the relevant input to assertions so a failure reads without opening the code.
- **No logic in tests** beyond a loop over cases: no conditionals that decide what to assert.
- **Helpers** are named for what they do (`mustCreateDomain`), call `t.Helper()`, and live in the test file or a shared `<package>test` package.

## How to write the tests

- **Table-driven** with named cases, `t.Parallel()` in the test and in each subtest, `t.Context()` for contexts.
- **Assertions:** `require` for preconditions (stop on failure), `assert` for checks. `testifylint` rules apply (`require.ErrorIs`, `assert.Len`, `assert.Empty`).
- **Test behaviour, not implementation.** Assert on returned values, stored state, emitted errors and reason codes. A test that only checks "no error" is incomplete.
- **Every error branch** in security- or policy-critical code has a case. Every policy gate has a pass and a fail case.
- **Fakes over mocks.** Use the in-memory driver of a port. Use `go.uber.org/mock` only for awkward external boundaries.
- **Port contract suites:** a single `RunXxxSuite(t, newDriver func(t) ports.Xxx)` exercised by every driver.
- **Time:** inject `clock.Clock`; for timers and rate limiters use `testing/synctest`. No `time.Sleep`.
- **Golden files** (`testdata/*.golden`, `-update` flag) for MIME output, DNS plans, tool schemas, OpenAPI fragments.
- **Fuzzing:** every parser of external input (SMTP commands and DATA framing, MIME headers, search queries, key formats, VERP) has `FuzzXxx` with seeds in `testdata/fuzz/FuzzXxx`. Fuzz targets assert invariants (no panic, round-trip equality, rejection of bare LF), not just "does not crash". Every normaliser (`Canonical*`, `Normalize*`) has a fuzz target asserting idempotence: its output is accepted and maps to itself (`scripts/check-normalizer-fuzz.sh`).
- **Integration tests** carry `//go:build integration`, use testcontainers, clean up with `t.Cleanup`, and never depend on test order.
- **No network, no real time, no shared global state** in unit tests; they must pass with `-short`, `-race`, and `-shuffle=on`.
- **Test data** never contains real personal data or real secrets. Generate keys in the test.

## Review checklist

- [ ] New code paths have tests, including failure paths and boundary values.
- [ ] Every category of "What comprehensive means" that applies has cases; test names read as the rule they check.
- [ ] Coverage thresholds hold locally.
- [ ] Parsers have fuzz targets; time-based logic uses an injected clock or synctest.
- [ ] A wall-clock budget uses `testtiming.Scale` (CPU work) or says why load cannot break it (`// timing: <reason>`).
- [ ] Integration tests tagged and self-contained.
