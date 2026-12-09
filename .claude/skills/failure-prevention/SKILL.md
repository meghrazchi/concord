---
name: failure-prevention
description: Turn every failure into a guard so the same class of problem cannot happen again — CI or check failures, failed deploys, broken builds, bugs found in review or end-to-end runs, flaky tests, bypassed hooks. Covers reproducing, root cause, fixing, generalizing to the whole failure class, adding the cheapest automated guard (test, pre-commit or pre-push check, preflight step, CI job), and recording the class. Use whenever something fails and is fixed, before pushing, and when adding a new kind of file, config language or tool to the repo.
---

# Failure prevention

A failure is fixed only when the **class** of failure it belongs to is guarded
by something automatic. A fix alone repairs one instance; a guard prevents the
next one.

## When something fails

1. **Reproduce locally** with the same tool and version CI uses
   (`scripts/hooks/tool.sh <tool>` runs the pinned one). If it cannot be
   reproduced locally, that is a gap: fix the gap first.
2. **Find the root cause**, not the symptom. Ask "why did nothing catch this
   before it was pushed?" — that answer is the real defect.
3. **Fix** it on a `fix/` or `bugfix/` branch (git-flow skill).
4. **Generalize.** Name the class (table below), then search the repo for
   other instances of the same pattern and fix those too.
5. **Guard** the class with the cheapest automatic check that would have
   failed (order of preference):
   1. a unit or contract test next to the code;
   2. a pre-commit hook (`lefthook.yml`), for anything decidable from staged files;
   3. a step in `scripts/preflight.sh` (pre-push), triggered by the paths it concerns;
   4. `test/e2e` via `scripts/e2e-local.sh`, for failures that only appear when services are connected;
   5. a CI job, only for what cannot run locally.
   Prove the guard works: it must fail on the broken version and pass on the fix.
6. **Record** the class below if it is new (one row, generic wording, one
   example at most). Keep the table about classes, never a changelog of incidents.

## Rules that prevent whole classes

- **Run what CI runs, before pushing.** `make preflight` (and the pre-push
  hook) mirror every CI check that matches the changed paths. When CI gains a
  check, preflight gains it in the same change.
- **Never bypass hooks** (`--no-verify`, `core.hooksPath=/dev/null`). If a hook
  cannot run on a machine, make it runnable (`scripts/hooks/tool.sh` falls back
  to `go tool`, Docker or `npx` at the pinned version) instead of skipping it.
- **Execute every file type you change.** Any new config language, DSL or
  script type (CEL, Rego, YAML policies, shell, SQL, Helm, workflow files) needs
  a validator in preflight before the first change to it is merged. Text that is
  never executed locally will fail in CI or production.
- **Test across boundaries, not only inside them.** Each side of a contract
  (adapter and core, client and server, migration and runtime role, build
  output and deploy reference) passing its own tests proves nothing about the
  pair. Every cross-service path gets an end-to-end assertion.
- **One source of truth for names and versions.** Image names, tool versions,
  ports, env var names and enum strings are defined once and referenced; a
  check compares any copy that cannot reference the source.
- **Least privilege, verified by running it.** Roles, permissions and
  capabilities are exercised by the e2e run with the real role, never assumed.
- **Fixtures look fake on purpose.** Test secrets are obviously synthetic; a
  scanner false positive is pinned by fingerprint in `.gitleaksignore`, never
  silenced broadly.
- **Generated and lock files are regenerated, never hand-merged.** Resolve
  conflicts by regenerating (`go mod tidy`, `make generate`) and check that the
  result is current.

## Failure classes

| Class | Typical signal | Guard |
|---|---|---|
| Unexecuted config or DSL | Policy, workflow or script fails only in CI | Validator for that file type in preflight and pre-commit |
| Cross-boundary contract mismatch | Each side's tests pass, the integrated path fails | E2E assertion through the real services; contract test on the shared enum or value |
| Build and deploy naming drift | Deploy or verification can't find the built artifact | One naming source; a check that every reference matches the build flags |
| Environment privilege mismatch | Works with superuser or in tests, fails with the real role | E2E run with the production role set |
| Check not runnable locally | "Tool not installed", so the check was skipped | Pinned fallback in `scripts/hooks/tool.sh` |
| Check depends on one runtime | A broken Docker or full disk disables every containerized check at once | Prefer a native pinned build (`go run tool@version`); containers only as the last fallback; the same version pin locally and in CI |
| Bypassed hook or gate | CI catches what a local hook would have caught | Hooks installed by `make setup`; preflight on pre-push; never bypass |
| Scanner false positive | Secret or lint scanner flags test data | Synthetic fixtures; a pinned, fingerprinted exception |
| Generated or lock file drift | Generated code or go.sum is out of date | Regenerate, then a diff check in preflight |
| Tools disagree | A linter rejects what a formatter produces (tabs from gofmt in Markdown code blocks) | Configure the linter to accept the formatter's output for the whole class, not per file |
| Unbounded input arithmetic | Fuzzing finds overflow, wraparound or panics on extreme values (a huge Retry-After wrapping to a negative delay) | Saturate or reject at the parse boundary; keep the input as a fuzz seed; short fuzz of changed packages in preflight |
| Flaky infrastructure | A check fails with no reproducible finding (fuzz engine timeout on a busy runner; a testcontainers reaper race when parallel packages start reapers at once) | Remove the racing component where it has no purpose (no reaper on throwaway CI runners); otherwise retry only that specific, recognized engine failure, once; any real finding still fails at once |
| Missing platform prerequisite | An external API answers 401/403/404 because a repository, cloud or account setting is off; a step uses a label, environment or variable nobody created | Create what the step can create itself, idempotently (`gh label create --force`); otherwise a pre-step that probes the prerequisite and fails with the exact setting to change; never skip the gate |
| Path that only runs after merge | Release, tag, deploy or scheduled (nightly) jobs fail on main, where nothing can be fixed before it ships | Rehearse the same steps without publishing on the PR into main (release dry run); every scheduled workflow also runs, shortened, on pull requests that change it, and its alerts fire only for the schedule (`scripts/check-scheduled-workflows.sh`) |
| Eventually consistent external service | A registry or API denies the first write while it creates the resource, then accepts the same write | Serialize the writes and retry with backoff a bounded number of times; a persistent error still fails |
| Test asserts assumed behavior | A new test fails against correct code | Assert against the documented contract (API.md, proto), not memory |
| Wrong input shape for a third-party step | An action or tool rejects its input only when the release runs (a list of image refs passed where a file path was expected) | Move the transform into a script with a golden `scripts/test-*.sh`, run by preflight and CI through `scripts/run-script-tests.sh`; read the step's documented input format |
| Check skipped by a path filter | A CI job reports "skipping" on a PR that changes the files its checks read | Every job's `if:` filter covers the inputs of every step in it; when a step is added to a job, extend the filter in the same change |
| Hook rewrites generated output | A formatter hook reformats committed generated code, so the regenerate-and-diff check fails later | Every rewriting hook excludes generated paths (`gen/**`, `storedb/**`); preflight regenerates buf and sqlc output and diffs it |
| Partial failure recorded as success | A retried step skips what its failed run left half-done (`CREATE INDEX CONCURRENTLY IF NOT EXISTS` skipping the INVALID index a timeout left) | Make the retry repair the leftover, and a post-condition check that fails while the leftover exists (`Migrate` refuses invalid indexes) |
| Test depends on chance | A test passes alone and fails in a later run (it assumed list order, timing or map iteration) | Assert on identity, not position; preflight and CI repeat the changed packages' tests in random order (`-shuffle=on -count=10`). The nightly `stress` job repeats every package, so a latent one surfaces before an unrelated change to its package is blocked by it (a BDAT test that assumed one 421 line before EOF). A tool's own nondeterminism (the fuzzing engine's "context deadline exceeded" when workers cannot stop in time) is retried only when it left no finding, with less load each time (`scripts/fuzz.sh`: three attempts, fewer workers), and the retry path has a test |
| Signal a test can drop | A fake signals "I got here" or collects output with a non-blocking send (`select` with `default`), so when nobody is ready yet the value is lost: the test hangs until the 10-minute timeout, or an assertion checks only part of what was written (TestIdempotencyInProgress hung CI; a stderr sink dropped writes past 64 under a "key never printed" check) | Park the first call with `sync.Once` and close a channel; collect output in a mutex-guarded buffer; wait on the signal and on the call's own result in one `select`, so a missed signal fails at once. `scripts/check-test-handshakes.sh` refuses a non-blocking send in any test (preflight and CI) |
| Dead server that comes back | A test fakes "the server is down" by starting a server, keeping its address and closing it; tests run in parallel and the kernel hands the freed port to the next test that listens, so the "down" server answers and the test fails at random (TestServerDownIsUnavailable reached another test's Valkey) | `internal/platform/testnet`: `DeadAddr`/`DeadURL` hold the port and reset every connection, `RefusingHTTPClient` refuses the dial, `UnreachableAddr` fails any dial; `scripts/check-dead-server-tests.sh` (preflight, CI) refuses a server closed after its address was kept |
| Wall-clock budget tuned on one machine | A latency assertion passes locally and fails in CI (the fastest of 50 lint runs took 63 ms against a 50 ms budget under `-race` on a shared runner) | CPU budgets use `testtiming.Scale` (widened under the race detector) and `testtiming.Budget`; a bound that only waits carries `// timing: <reason>`; `scripts/check-timing-budgets.sh` in preflight and CI rejects a bare sub-second assertion |
| Resource exhaustion reported as a code failure | "build failed" or a container error with no code cause (a full disk) | Check the resource before the checks run and fail with the resource named and the fix (preflight's free-disk check) |
| Parallel branches collide on a sequence | Each branch passes alone; whichever merges second breaks (goose refuses a migration numbered below the database's version) | Check new sequence numbers against the target branch's current highest in preflight and CI (`scripts/check-migration-order.sh`) |
| Parallel branches edit one shared block | Every merge after the first conflicts on the same lines of a shared list (the `[Unreleased]` section of `CHANGELOG.md`), so each merge needs a manual resolution and CI does not run on the conflicting pull request | One file per change, assembled at release (`changelog.d/` fragments, `scripts/changelog-release.sh`); `scripts/check-changelog.sh` in preflight and CI rejects direct edits of the shared block. Append-only tables that stay in one file (this table, the threat model) use `merge=union` in `.gitattributes` |
| Cleanup runs after a failed step | A branch, worktree or file is deleted although the push or merge before it failed (a pull request closed unmerged) | Destructive cleanup goes through a script that verifies the precondition itself (`scripts/cleanup-merged.sh` deletes only branches contained in the remote target) |
| Duplicated rule drifts | A fix lands in one copy of a rule (preflight) but not its twin (CI), which then fails or checks something else | One script both call (`scripts/changed-go-packages.sh`), with its own test; never re-implement a selection in workflow YAML |
| Inherited environment escapes a sandbox | A test meant for a temporary directory changes the real repository, home or account, because a variable it inherited (`GIT_DIR` from a git hook, `KUBECONFIG`, cloud credentials) overrides the directory it runs in | Run such tests through one runner that clears the inherited variables and compares a snapshot of the real thing before and after (`scripts/run-script-tests.sh`); test the runner against a sentinel, never against the real target |
| Gate measured only in CI | A check passes locally and fails in CI because preflight never runs it or measures it differently (a file at 94.9% in a 95% package; package-level numbers looked fine) | Run the gate in preflight on the same artifact CI uses (the unit profile from the same `go test` command) and scope it to what the branch changed (`scripts/check-coverage-changed.sh`); a script test proves it fails |
| Gate that cannot fail | A quality gate reports a number but always exits 0 (a threshold flag the tool ignores), or measures nothing (every mutant "timed out") | A test that runs the gate on a known-bad and a known-good input and asserts it fails and passes (`scripts/test-mutation-gate.sh`); tool settings in its config file, where the test exercises them |
| Cost grows with item count against a fixed limit | A job that fit its timeout is cancelled after targets, packages or files were added (a fixed time per fuzz target) | Give the job one total budget and divide it by the count found at run time (`FUZZ_BUDGET`); a test that the split holds. Apply it to every job that loops over items, not only the one that failed (the PR fuzz job kept 20 s per target after the nightly got a budget, and reached 22 min at 51 targets) |
| Job without a time bound | A hung job shows as "pending" for hours (GitHub's default timeout is 6 h) and holds a runner | Every job sets `timeout-minutes` at a few times its measured duration; `scripts/check-workflow-timeouts.sh` in preflight and CI rejects a job without one |
| Cost grows with item count against a fixed limit | A job that fit its timeout is cancelled after targets, packages or files were added (a fixed time per fuzz target) | Give the job one total budget and divide it by the count found at run time (`FUZZ_BUDGET`); a test that the split holds |
| Over-broad configuration | A one-shot command or Job fails on, or must be given, settings it never uses (a migration Job needing KEKs and tokens because it loads the server's whole configuration) | The command loads its own configuration struct; a test runs it with exactly the documented minimal environment (no inherited or default variables) and with unrelated invalid variables set |
| Bound checked before a transform that grows the value | A normaliser accepts its input, but its own output is rejected or exceeds a limit (a resource URI under 2000 bytes that escaping took past it, found by the idempotence fuzz) | Check bounds and rules on the transformed value, not only the raw one; every normaliser (`Canonical*`, `Normalize*`) is called from a Fuzz test asserting f(f(x)) == f(x) (`scripts/check-normalizer-fuzz.sh` in preflight and CI) |
| Linter reads untracked tool output | A repo-wide glob lints third-party files a tool downloaded into the tree (provider READMEs under `.terraform/`), so lint fails only on machines that ran the tool | Linters take their file list from Git (`gitignore: true` in `.markdownlint-cli2.yaml`); every tool cache directory is in `.gitignore` |
| Monitoring that cannot fire | An alert, SLO or dashboard selects a metric, histogram bucket or probe label nothing exports (a typo, a metric renamed in Go, a 1 s bucket on a histogram whose boundaries are 0, 5, 10), so it stays silent; a redaction processor missing from one pipeline | Check every rule and dashboard against the instruments in the code, the recorded rules, the allow-listed exporters and the defined probes; unit-test the alerts with promtool; run the collector on planted PII (`scripts/check-observability.sh`, in preflight for Go changes too) |
| Dependency that nothing updates | A scanner fails on a newly published vulnerability in a module nobody watches (a nested tools module kept a vulnerable `golang.org/x/net` while the root module was current) | Every manifest is listed in `.github/dependabot.yml` (`scripts/check-dependency-updates.sh` in preflight and CI); `scripts/check-vulns.sh` runs pinned govulncheck on every Go module |
| Telemetry that cannot measure its objective | An SLO, alert or canary gate has no data or cannot fail: a server without request metrics, a histogram on the SDK default buckets in the wrong unit, a label that is unbounded or personal | Central buckets by unit and an attribute deny list in `internal/platform/telemetry`, applied by every meter provider; `TestInstrumentsFollowTheMetricRules` checks every instrument in the code; the rule checker compares rules with the exported names and buckets (read from the same central boundaries) |
| Names that collide only where they are applied | Each file is valid and every local check passes, but the target system keys objects by name, so one silently replaces the other (the SMTP alert rules and SMTP SLO rules were both PrometheusRule `monitoring/concord-smtp`) | Check uniqueness of the key the target system uses (kind, namespace, name) across all sources before merge (`scripts/check-observability.sh`); generated objects get a suffix that cannot clash with hand-written ones |
| Gate that silently disables itself | A check prints a warning ("Can't find lefthook in PATH", "tool not installed, skipping") and exits 0, so the commit, push or job goes through unchecked; it starts after something unrelated deletes a dependency (a cache clean removed the only lefthook binary) | Gates fail closed: a missing tool, a broken install or a skip variable (`LEFTHOOK=0`) is an error that names the repair. A test proves the gate refuses when its tool is gone (`scripts/test-git-hook.sh`), the tool lives outside any cache (`<git-common-dir>/concord-tools/`), and preflight verifies the installed gate is the current one. No preflight step is conditional on its tool being installed (`scripts/test-preflight-fail-closed.sh`) |
| Pinned upstream source moved or retired | A pinned dependency (chart repository, image registry, download URL) starts answering 403 or 404 after the project moves it; every pull request that happens to fetch it fails for a reason unrelated to the change | A scheduled job fetches every pinned upstream source (`scripts/check-upstream-charts.sh` in `nightly.yml`) and opens an issue when one fails; move to the project's new location, which its release notes announce |
| Transient network failure fails a check | A check that downloads something (an upstream chart, a schema, an index) fails on one reset connection or timeout, unrelated to the change, and blocks the pull request (CI lost two Istio chart downloads to "connection reset by peer") | Every network fetch in a check goes through `scripts/retry-network.sh`: it retries only transient network errors (reset, timeout, DNS, 429, 5xx) with backoff, returns any other failure at once, and keeps only the successful attempt's output; its test covers retry, give-up and no-retry |
| Tool failure reported as a content failure | A check whose tool could not run (no network to download it, a build error) reports the result of the missing output instead ("generated files are stale", "no findings"), so people fix the wrong thing or retry blindly | Every step checks the exit status of each tool it runs and reports a tool failure as one, before comparing output; in shell, chain commands with `&&` inside a function called from a condition (where `set -e` is off). A test runs the check with the tool replaced by `false` and asserts the tool-failure message |
| Access rule with a granting default | An authorization rule ends in a fallback that grants ("else Viewer", `default: allow`, a wildcard role), so a strict mode or deny list never fires and every authenticated account gets in (Grafana SSO gave every identity-provider account read access to all logs and traces) | Access is allow-listed: every grant is guarded by an explicit group or scope test, the fallback is a denial, and a check rejects a rule with an unguarded alternative (`scripts/check-sso-access.sh` in helm lint) with a test that inserts the fallback |
| Hand-kept copy of a list the repository already holds | A script keeps its own list of services, charts or files, and a new entry is missing from it (image verification checked four services while five were deployed) | Derive the list from its source of truth (`scripts/deployed-services.sh`: a chart with a binary) and have every consumer default to it; a test fails when a consumer keeps a literal list |
| Check whose rule predates what it checks | A check written for one shape of the thing fails every real case (replicas counted on workloads an autoscaler scales), so its failures are ignored and a real one goes unnoticed | The rule lives in its own script with a fixture test for every shape it must accept and refuse (`scripts/check-workload-replicas.sh`); a deliberate exception is declared on the object (`concord.io/singleton`), never assumed by the check |
| Internal address handed to an outside party | A URL, link or redirect built from a cluster or private address (an S3 endpoint inside the cluster, signed into download URLs for webhook receivers) works in every test and fails for every real recipient | Configuration that produces outward URLs refuses a cluster-internal or private host in prod, with a test per address kind (`internalEndpoint` in `internal/inbox`) |
| Two copies of a single-writer loop | A control loop that is safe once races itself when scaled or rolled out (two reconcilers create the same principal and report a conflict) | The deployment declares the loop a singleton (concord-lib `singleton`: one replica, `Recreate`, no autoscaler or canary, refused at render time otherwise); work that must scale runs in a separate role |
| Construct that is slow only on one shell | A script is correct everywhere but a construct is quadratic on one interpreter (bash 3.2 on macOS replaces `${var//[[:space:]]/}` character by character), so it passes CI and hangs locally once the input grows (a release's changelog section) | Avoid the construct on unbounded input (grep or tr instead); `scripts/test-shell-portability.sh` rejects it in every script |
| Guard that compares state others also change | A before-and-after check fails on a change it did not cause, because other actors change the same shared state at the same time (another worktree set a branch upstream or deleted a merged branch in the shared git config while script tests ran), so correct work is blocked and people learn to distrust the guard | Compare only the state the guarded actor could change and nobody else does (core settings, this checkout's HEAD, new refs no worktree has checked out); a test proves a concurrent unrelated change passes and a real one still fails (`scripts/test-run-script-tests.sh`). A test of the guard itself works on a throwaway copy, never on the shared state, or it trips the guard in every other run at the same time |
| Gate that passes by doing nothing | A job, target or test reports success without having checked anything: the job is switched off by a repository variable nobody sets, a test skips because its settings are missing, a loop skips a package that is gone, an artifact path or script it names does not exist (the e2e and load jobs stayed off for months while naming `test/load/*.js` and a compose overlay that never existed) | A check that every path a workflow, the Makefile, the coverage configuration or a compose file names exists, with an allowlist that can only shrink (`scripts/check-referenced-paths.sh`); in CI a test fails instead of skipping when its settings are missing; a missing input is an error, never a skip; a job that needs no outside environment is never gated on a variable; a step whose failure matters fails the job instead of printing a warning |
| Scanner that skips what it cannot read | A scanner reports a clean result for input it never analysed, with only a warning (Trivy skipped every service chart whose library dependency was not built, and the app-of-apps that needs an environment value) | Prepare the input the way the real tool chain does before scanning (`scripts/build-chart-deps.sh`); the check fails on the scanner's skip and parse warnings (`scripts/check-trivy-config.sh`); exclusions live in the scanner's configuration with a reason, never as silent skips |
| Findings that live only on a dashboard | A pull-request check reports only findings on the lines the pull request changed, so findings whose source and sink arrived in different pull requests accumulate on the integration branch where nobody looks, and surface only at release | After every analysis, including a pull request's merge ref, open findings of medium severity or above fail the run (`open-alerts` in `security.yml`), so they block the merge instead of failing develop after it; each is fixed or dismissed with its reason recorded. A guard that runs only after the merge is checked on pull requests too, or a failing post-merge run is watched and reported |
| Validated copy beside the raw value | One layer validates an input and keeps the clean copy for itself, while a later handler reads the original (the API checked `X-Request-Id` for its response but the tools mount read the client's raw header into audit records and logs) | The validating layer replaces the original (the middleware rewrites the request header) and the consumer validates again; a test sends a bad value through the whole stack and asserts the consumer sees the clean one |

Examples, one line each: a CEL typo in a Kyverno policy reached CI because
policies were never run locally (unexecuted DSL). The tools adapter wrote a
`PENDING` audit result that the core rejected (cross-boundary contract). ko
image names differed between the build and the charts (naming drift). The
migrator role lacked `CREATEROLE` that the first migration needed (privilege
mismatch).

## Before declaring any change done

```bash
make preflight          # every CI check matching the changed paths
make preflight E2E=1    # plus the local end-to-end run, for cmd/, internal/ or deploy/compose changes
```
