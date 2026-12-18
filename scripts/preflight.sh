#!/usr/bin/env bash
# Runs, locally, every check CI would run on the files changed since BASE
# (default origin/develop), so a push never fails CI for a reason we could
# have caught here. The pre-push hook runs it; `make preflight` runs it by
# hand. Add a check here whenever CI catches something this script did not
# (see .claude/skills/failure-prevention).
#
# Usage: scripts/preflight.sh [--e2e] [--all]
#   --e2e  also boot the local stack and run test/e2e (scripts/e2e-local.sh)
#   --all  run every check, not only those matching the changed files
set -euo pipefail

root="$(git rev-parse --show-toplevel)"
cd "$root"
tool="$root/scripts/hooks/tool.sh"
base="${BASE:-origin/develop}"
e2e=false all=false
for a in "$@"; do
  case "$a" in
    --e2e) e2e=true ;;
    --all) all=true ;;
    *) echo "usage: $0 [--e2e] [--all]" >&2; exit 2 ;;
  esac
done

git rev-parse --verify -q "$base" >/dev/null || base="$(git rev-list --max-parents=0 HEAD | tail -1)"
changed="$( { git diff --name-only "$base"...HEAD; git diff --name-only HEAD; } | sort -u)"
touches() { $all || grep -Eq "$1" <<<"$changed"; }

# Resources first: a full disk makes Go report "build failed" and Docker
# fail in unrelated ways, which reads as a code problem.
# The checks themselves fill the disk (builds, fuzz corpora, containers), so a
# failed step checks the space again: a disk that ran out mid-run is named as
# the cause instead of reading as a failed build or fuzz target.
min_free_gb="${PREFLIGHT_MIN_FREE_GB:-3}"
cache="$(go env GOCACHE 2>/dev/null || echo "$HOME")"
free_disk_kb() { df -Pk "$(dirname "$cache")" | awk 'NR==2 {print $4}'; }
disk_is_low() { (( $(free_disk_kb) < min_free_gb * 1024 * 1024 )); }
report_low_disk() {
  echo "!! preflight: only $(( $(free_disk_kb) / 1024 )) MiB free on the Go cache's disk (need ${min_free_gb} GiB)." >&2
  echo "   Free space first, for example: go clean -cache (it is rebuilt on demand)." >&2
}
if disk_is_low; then
  report_low_disk
  exit 1
fi

failed=()
step() {
  local name="$1"; shift
  echo ">> preflight: $name"
  if ! "$@"; then
    failed+=("$name"); echo "!! preflight: $name FAILED" >&2
    if disk_is_low; then
      report_low_disk
      echo "   The disk filled up during this run: \"$name\" may have failed for lack of space, not because of the code." >&2
    fi
  fi
}

# Every push: history and commit hygiene.
commit_messages() {
  local bad=0 subject
  while IFS= read -r subject; do
    grep -Eq '^(feat|fix|perf|refactor|docs|test|build|ci|chore|revert)(\([a-z0-9-]+\))?!?: .{3,}|^Merge ' <<<"$subject" \
      || { echo "not a Conventional Commit: $subject" >&2; bad=1; }
  done < <(git log --format=%s "$base"..HEAD)
  git log --format=%B "$base"..HEAD | "$root/scripts/check-no-attribution.sh" - || bad=1
  return "$bad"
}
step "commit messages" commit_messages

# The hooks that run this script must be the fail-closed shim. Hooks written
# by `lefthook install`, or an old copy of the shim, pass silently when
# lefthook is missing, so a push could skip every check.
hooks_installed() {
  local common h bad=0
  common="$(git rev-parse --path-format=absolute --git-common-dir)"
  for h in pre-commit commit-msg pre-push; do
    cmp -s "$root/scripts/hooks/git-hook.sh" "$common/hooks/$h" \
      || { echo "$common/hooks/$h is not the current scripts/hooks/git-hook.sh: run 'make hooks'" >&2; bad=1; }
  done
  [[ -z "$(git config --get core.hooksPath)" ]] \
    || { echo "core.hooksPath is set, so these hooks do not run: run 'make hooks'" >&2; bad=1; }
  return "$bad"
}
if [[ -z "${CI:-}" ]]; then step "git hooks fail closed" hooks_installed; fi
step "secrets (gitleaks)" "$tool" gitleaks git --log-opts="$base..HEAD" --redact --no-banner --exit-code 1
step "SOPS files encrypted, no creds.json" "$root/scripts/check-sops-encrypted.sh"

if touches '\.go$|^go\.(mod|sum)$|^\.golangci'; then
  step "go mod tidy" go mod tidy -diff
  step "go build + vet" sh -c 'go build ./... && go vet ./...'
  step "golangci-lint" "$tool" golangci-lint run ./...
  # The same command and profile as `make test` and CI's test job, so the
  # coverage check below measures exactly what CI's coverage gate measures.
  unit_cov="$(mktemp)"
  step "unit tests (-race)" go test -short -race -shuffle=on -count=1 -covermode=atomic -coverpkg=./... -coverprofile="$unit_cov" ./...
  step "coverage of changed strict packages" "$root/scripts/check-coverage-changed.sh" "$unit_cov" "$base"
  rm -f "$unit_cov"
  step "MCP conformance (reference client)" go test -tags=conformance -race -count=1 ./cmd/mcp/...
  # Packages this branch changed that build without tags (one definition,
  # shared with CI's stress step).
  fuzz_pkgs="$("$root/scripts/changed-go-packages.sh" "$base")"
  if [[ -n "$fuzz_pkgs" ]]; then
    # Repeat their tests in random order: one run misses tests that depend
    # on ordering, timing or map iteration.
    # shellcheck disable=SC2086 # one word per package
    step "stress tests (changed packages)" go test -short -race -shuffle=on -count="${PREFLIGHT_STRESS_COUNT:-10}" $fuzz_pkgs
    # Short fuzz run of the changed packages (CI fuzzes every target).
    step "fuzz smoke (changed packages)" env FUZZ_PKGS="$fuzz_pkgs" FUZZTIME="${PREFLIGHT_FUZZTIME:-10s}" "$root/scripts/fuzz.sh"
  fi
fi
if touches '^internal/core/store/postgres/migrations/|^\.github/workflows/ci\.yml$'; then
  # CI lints the same glob; a stale path there silently lints nothing.
  migrations_linted() {
    grep -q "pattern: internal/core/store/postgres/migrations/\*.sql" .github/workflows/ci.yml \
      || { echo "ci.yml squawk pattern does not match internal/core/store/postgres/migrations" >&2; return 1; }
    "$tool" squawk internal/core/store/postgres/migrations/*.sql
  }
  step "squawk (migrations)" migrations_linted
  # goose refuses migrations numbered below the database's version.
  step "migration order" "$root/scripts/check-migration-order.sh" "$base"
fi
if touches '^internal/core/store/postgres/(migrations|queries|storedb)/|^sqlc\.yaml$'; then
  step "sqlc code is current" sh -c 'go tool sqlc vet && go tool sqlc generate && git diff --exit-code -- internal/core/store/postgres/storedb/'
fi
if touches '^proto/|^buf\.'; then
  step "buf lint + format" sh -c 'go tool buf lint && go tool buf format --diff --exit-code'
  step "generated code is current" sh -c 'go tool buf generate && git diff --exit-code -- gen/'
fi
if touches '^internal/httpapi/openapi(\.json|-breaking-exceptions\.txt)$|^scripts/check-openapi-breaking\.sh$'; then
  step "REST contract not broken (oasdiff)" "$root/scripts/check-openapi-breaking.sh" origin/main
fi
if touches '^CHANGELOG\.md$|^changelog\.d/'; then
  step "changelog entries are fragments" "$root/scripts/check-changelog.sh" "$root" "$base"
fi
if touches '\.go$|^scripts/check-normalizer-fuzz\.sh$'; then
  step "normalisers are fuzzed" "$root/scripts/check-normalizer-fuzz.sh"
fi
if touches '_test\.go$|^scripts/check-timing-budgets\.sh$'; then
  step "wall-clock assertions survive slow runs" "$root/scripts/check-timing-budgets.sh"
fi
if touches '_test\.go$|^scripts/check-test-handshakes\.sh$'; then
  step "tests never drop a signal (non-blocking sends)" "$root/scripts/check-test-handshakes.sh"
fi
if touches '\.go$|^scripts/check-nats-subscribe-flush\.sh$'; then
  step "NATS subscriptions are flushed before use" "$root/scripts/check-nats-subscribe-flush.sh"
fi
if touches '_test\.go$|^scripts/check-dead-server-tests\.sh$'; then
  step "tests never dial a closed server's port" "$root/scripts/check-dead-server-tests.sh"
fi
if touches '_test\.go$|^scripts/(test-)?check-httptest-client\.sh$'; then
  step "httptest clients never use the shared default transport" "$root/scripts/check-httptest-client.sh"
fi
if touches '^test/load/'; then
  step "k6 helpers parse the core's /metrics" make -C "$root" load-lib-test
fi
if touches '^deploy/(charts|gitops)/|^internal/.*\.go$|^scripts/(test-)?check-bucket-declarations\.sh$'; then
  step "every bucket is declared with an expiry" "$root/scripts/check-bucket-declarations.sh"
fi
if touches '\.sh$'; then
  step "find exclusions never match the search root" "$root/scripts/check-find-exclusions.sh"
fi
if touches '^deploy/|^trivy\.yaml$|^\.trivyignore\.yaml$|Dockerfile|^scripts/(check-trivy-config|build-chart-deps)\.sh$'; then
  step "configuration scan: no finding, every chart scanned (trivy)" "$root/scripts/check-trivy-config.sh"
fi
# Always: moving or deleting any file can break a reference to it.
step "every referenced path exists (workflows, Makefile, coverage, compose)" "$root/scripts/check-referenced-paths.sh"
if touches '(^|/)go\.mod$'; then
  step "every Go module pins the same patched toolchain" "$root/scripts/check-go-toolchain.sh"
fi
if touches '(^|/)go\.(mod|sum)$'; then
  step "known vulnerabilities (govulncheck, every module)" "$root/scripts/check-vulns.sh"
fi
if touches '(^|/)go\.mod$|(^|/)package\.json$|\.terraform\.lock\.hcl$|^\.github/'; then
  step "every dependency manifest gets updates" "$root/scripts/check-dependency-updates.sh"
fi
if touches '^\.github/'; then
  step "actionlint" "$tool" actionlint
  step "scheduled workflows run on pull requests" "$root/scripts/check-scheduled-workflows.sh"
  step "every workflow job has a timeout" "$root/scripts/check-workflow-timeouts.sh"
fi
if touches '^scripts/|^\.github/|^Makefile$|^\.gremlins\.yaml$'; then
  # Every script that a workflow runs only after a merge has a scripts/test-*.sh.
  # One runner for preflight and CI: it isolates the tests from the git
  # variables this hook inherits and fails if any test changes the repository.
  step "script tests" "$root/scripts/run-script-tests.sh"
fi
if touches '\.sh$'; then
  shellcheck_all() { git ls-files -z '*.sh' | xargs -0 "$tool" shellcheck --severity=warning; }
  step "shellcheck" shellcheck_all
fi
# deploy/infra and deploy/dns: one script each, shared with infra.yml and
# dns.yml. The egress cross-check reads both trees and the inventories.
if touches '^deploy/infra/|^deploy/kumomta/egress-inventory\.json$|^scripts/check-infra\.sh$|^scripts/hooks/tool\.sh$'; then
  step "infra (tofu fmt, validate, test; tflint; trivy)" "$root/scripts/check-infra.sh"
fi
if touches '^deploy/dns/|^deploy/infra/envs/|^deploy/kumomta/egress-inventory\.json$|^scripts/check-(dns|egress-dns)\.sh$|^scripts/hooks/tool\.sh$'; then
  step "dns (dnscontrol check; egress PTR, A and SPF)" "$root/scripts/check-dns.sh"
fi
# Alert rules, SLOs, dashboards, runbooks and the collector config, and the
# Go code whose metric names the rules read (a renamed metric breaks a rule).
if touches '^deploy/observability/|^docs/runbooks/|^scripts/check-observability\.sh$|^scripts/hooks/tool\.sh$|^Makefile$|(^|/)(internal|cmd|pkg)/.*\.go$'; then
  step "observability (rules, runbooks, metric names, promtool, collector)" "$root/scripts/check-observability.sh"
fi
if touches '^web/|^\.github/workflows/ci\.yml$'; then
  # The same checks as CI's web job (Lighthouse only when CHROME_PATH is set).
  step "web console (lint, types, unit tests, build, size, e2e + axe)" make -C "$root" web-check
fi
if touches '^web-staff/|^internal/staffapi/routes\.go$|^internal/staff/role\.go$|^\.github/workflows/ci\.yml$'; then
  # The same checks as CI's web-staff job (its tests read the backend's menu and permission tables).
  step "staff console (lint, types, unit tests, build, size, e2e + axe)" make -C "$root" web-staff-check
fi
if touches '^deploy/policies/'; then
  step "kyverno policy tests" "$tool" kyverno test deploy/policies
fi
if touches '^deploy/(charts|gitops|policies|observability|infra)/|^deploy/kumomta/egress-inventory\.json$|^scripts/(helm-lint\.sh|check-(endpoints|alertmanager|chart-pins|sso-access|image-policy-identity)\.sh|endpoint-allowlist\.txt|hooks/tool\.sh)$'; then
  # Every chart and every environment as Argo CD renders it: kubeconform,
  # kyverno admission policies, cross-chart settings, in-cluster addresses
  # and Alertmanager routing.
  # No helm is a failure, not a skip: a missing tool must not pass the gate.
  helm_lint() {
    command -v helm >/dev/null || { echo "helm is not installed; install it (CI uses azure/setup-helm) and rerun" >&2; return 1; }
    "$root/scripts/helm-lint.sh"
  }
  step "helm lint + render + validate" helm_lint
fi
if touches '\.go$|^go\.mod$|^deploy/charts/|^deploy/gitops/|^scripts/(check-env-wiring\.sh|env-wiring-allowlist\.txt)$'; then
  # Every environment variable a binary reads is wired in its chart.
  step "env vars wired in charts" "$root/scripts/check-env-wiring.sh"
fi
if touches '\.md$'; then
  step "markdownlint" "$tool" markdownlint '**/*.md' '#node_modules' '#.worktrees'
fi
if touches '(^|/)(cmd|internal|deploy/compose|test/e2e)/' && $e2e; then
  step "end-to-end (local stack)" "$root/scripts/e2e-local.sh"
fi

if ((${#failed[@]})); then
  printf '!! preflight failed: %s\n' "${failed[@]}" >&2
  exit 1
fi
echo ">> preflight: all checks passed"
