---
name: naming
description: Naming conventions and readability rules for Concord — meaningful names for variables, parameters, functions, methods, types, packages, files, shell scripts, SQL, proto, Helm values, environment variables, metrics and log keys; how long a name must be for its scope; verbs for functions, nouns for values, is/has/can for booleans, units in names; keeping code modular and easy to read. Use whenever writing, reviewing or refactoring any code or configuration, and when naming anything new.
---

# Naming and readability

Code is read far more often than it is written. A reader should understand what a value holds or what a function does from its name alone, without scrolling to its declaration. Names are enforced by golangci-lint (`varnamelen`, `revive` naming rules, `predeclared`); this skill is the reasoning behind those rules and covers what no linter can check.

## Principles (every language)

1. **Say what it is, not what type it is.** `deliveryDeadline`, not `t2`; `activeMailboxes`, not `list`; `retryDelay`, not `d`.
2. **Length follows scope.** A name used within a few lines (a loop index, a closure argument) may be short. A name that lives across a function body, a parameter, a field or anything exported must be a full word or phrase. The linter refuses one- and two-letter names used more than 10 lines from their declaration.
3. **Functions are verbs, values are nouns.** `resolveRecipient`, `buildDKIMRecord`, `validateDomain`; `recipient`, `dkimRecord`, `domain`.
4. **Booleans read as a yes/no question:** `isActive`, `hasAttachments`, `canSend`, `shouldRetry`, `allowInsecure`. Never `flag`, `check`, `status` for a bool.
5. **Put the unit in the name when the type does not carry it.** `timeoutSeconds`, `maxBodyBytes`, `quotaRecipientsPerDay`. A `time.Duration` or a typed quantity needs no suffix.
6. **One concept, one word.** If the codebase says `organization`, do not also say `tenant`, `account` or `customer` for the same thing; if it says `credential`, not also `apiKey` for the same object. Follow the domain words of ARCHITECTURE.md and the proto.
7. **No noise words.** `data`, `info`, `item`, `obj`, `tmp`, `val`, `manager`, `helper`, `util`, `misc`, `common` say nothing. `userInfo` is `user`; `utils.go` is split by what it does.
8. **No abbreviations a newcomer must decode**, except the standard ones of the field (ID, URL, HTTP, DNS, SMTP, MX, SPF, DKIM, DMARC, TLS, JSON, SQL, RPC, TTL, IP). `cfg` and `ctx` are fine; `rcpt`, `dom`, `mbx`, `km`, `ix`, `st` are not.
9. **Negatives are positive names with a `!`.** `isEnabled`, not `isNotDisabled`.
10. **Rename when meaning changes.** A name that no longer matches what the code does is a bug.

## Go

- **Short names allowed only in short scopes**, and only these idioms: `ctx`, `err`, `ok`, `i`/`j`/`k` (indices), `n` (a count), `id`, `ip`, `tx`, `db`, `wg`, `mu`, `fn`, `tc`/`tt` (test cases), `in`/`out` (an RPC's request and response), `t`/`b`/`f`/`tb` (testing), `w`/`r` (HTTP handler). Everything else gets a word: `deps`, not `d`; `principal`, not `p`; `address`, not `a`; `query`, not `q`; `logger`, not `l`; `start`, not `t0`.
- **Receivers** are one or two letters from the type, the same on every method (`func (s *Service)`), never `this` or `self`.
- **Packages** are short, lower case, one word, singular, named for what they provide (`policy`, `dkim`, `tenancy`), never `util`, `common`, `helpers`, `models`. The package name is part of every call: `policy.Evaluate`, not `policy.PolicyEvaluate` (no stutter).
- **Exported identifiers** are MixedCaps with initialisms in one case: `UserID`, `HTTPClient`, `parseURL`.
- **Constructors** are `New` or `NewThing`; **getters** have no `Get` prefix (`Owner()`, `SetOwner()`), except where generated code or proto requires it.
- **Interfaces** of one method end in `-er` (`Scanner`, `Resolver`); larger ones name the role (`Store`, `Mailer`). Define them where they are consumed.
- **Errors**: sentinel values are `ErrSomething`, error types are `SomethingError` (enforced by `errname`); messages are lower case without punctuation.
- **Unexported and exported pairs** must not differ only by case (`issue` and `Issue`): name the helper for its step (`issueCredential`, `insertIssued`). `revive confusing-naming` enforces it.
- **Never shadow** a builtin (`len`, `new`, `copy`, `min`, `max`, `error`) or an imported package name (`url := url.Parse(...)` → `parsed`). `predeclared` and `revive import-shadowing` enforce it.
- **Tests** are `TestThing_condition` or `TestThingDoesWhat`; table cases have a `name` field that reads as a sentence (`"refuses an expired token"`).
- **Files** are lower case with underscores only for build variants and tests (`dkim.go`, `dkim_test.go`, `store_postgres.go` only if the package mixes drivers).

## Functions and modules

- **One function, one job**, named for that job. If the name needs "and", split it. If it needs a comment to say what it does, rename it first.
- **Keep functions short enough to read at once** (cyclop 15, gocognit 20 are the ceiling, not the target). Extract a well-named helper instead of a comment above a block.
- **Parameters**: at most four or five; beyond that pass a named options struct (`SendOptions`). No boolean flag parameters that switch behaviour (`send(msg, true)`): use two functions or an options field with a name.
- **Packages hold one concept** with a small exported surface; the rest is unexported. Dependencies point inward (architecture skill).

## Shell scripts

- File names are verb-noun in kebab case: `check-referenced-paths.sh`, `build-chart-deps.sh`; their tests are `test-<script>.sh`.
- Variables are lower snake case (`chart_dir`, `allowlist_file`); environment and exported variables upper snake case (`RETRY_ATTEMPTS`). No one-letter variables outside a three-line loop.
- Functions are lower snake case verb phrases (`expect_fail`, `build_deps`).

## SQL, proto, configuration, telemetry

- **SQL**: tables are plural snake case (`webhook_deliveries`), columns snake case, foreign keys `<table_singular>_id`, booleans `is_*`/`has_*`, timestamps `*_at`, indexes `<table>_<columns>_idx`.
- **Proto**: messages and services PascalCase, fields snake_case, enums `ENUM_NAME_VALUE` with `_UNSPECIFIED = 0`, RPCs verb-noun (`CreateMailbox`), as `buf lint` enforces.
- **Environment variables**: `CONCORD_<AREA>_<SETTING>` upper snake case, units in the name (`CONCORD_SMTP_PROXY_HEADER_TIMEOUT`).
- **Helm values**: lower camelCase keys (`replicaCount`, `databaseSizeLimit`).
- **Metrics**: `concord_<subsystem>_<thing>_<unit>`, counters end in `_total`, durations in `_seconds`, sizes in `_bytes` (observability skill).
- **Log keys**: snake_case, static messages (sloglint).

## Applying it

- New code follows this skill; golangci-lint fails a pull request that does not (`varnamelen`, `revive`, `predeclared`, `errname`).
- When touching existing code, rename unclear names in the lines you change.
- A rename of an exported identifier, a proto field, a JSON tag, a SQL column, an environment variable or a metric is an API change: follow the api-design, data-access and observability skills (deprecate, then remove), never a drive-by edit.
- In review, an unclear name is a real finding, not a nit.
