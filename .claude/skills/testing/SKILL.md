---
name: testing
description: How to test Concord code so it meets the coverage gates and catches real bugs — table-driven unit tests, fakes vs mocks, port contract suites, testcontainers integration tests, fuzzing of parsers, golden files, synctest for time, and the coverage thresholds (85% total, 95% for policy, tenancy, credential, crypto, smtpd). Use when writing or reviewing tests, or before declaring any Go change done.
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
- [ ] Coverage thresholds hold locally.
- [ ] Parsers have fuzz targets; time-based logic uses an injected clock or synctest.
- [ ] A wall-clock budget uses `testtiming.Scale` (CPU work) or says why load cannot break it (`// timing: <reason>`).
- [ ] Integration tests tagged and self-contained.
