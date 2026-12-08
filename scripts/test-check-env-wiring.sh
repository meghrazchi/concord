#!/usr/bin/env bash
# Tests scripts/check-env-wiring.sh on a throwaway module: a variable the
# Go code reads must be set or documented in its binary's chart values or
# an environment overlay, or allowlisted; a chart may not set a variable its
# binary never reads; a binary without a chart and a stale allowlist line
# fail; test-only variables are ignored.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-env-wiring.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
export GOWORK=off GOFLAGS=-mod=mod

reset() {
  rm -rf "$tmp/m"; mkdir -p "$tmp/m/cmd/foo" "$tmp/m/internal/cfg" "$tmp/m/deploy/charts/concord-foo" "$tmp/m/scripts"
  cd "$tmp/m"
  printf 'module example.com/m\n\ngo 1.22\n' > go.mod
  cat > internal/cfg/cfg.go <<'G'
package cfg

import "os"

// Config is loaded from CONCORD_ variables.
type Config struct {
	URL   string `env:"FOO_URL,required"`
	Token string `env:"FOO_TOKEN"`
}

// Mode reads a variable directly.
func Mode() string { return os.Getenv("CONCORD_FOO_MODE") }
G
  cat > internal/cfg/cfg_test.go <<'G'
package cfg

type testOnly struct {
	X string `env:"TEST_ONLY"`
}
G
  cat > cmd/foo/main.go <<'G'
package main

import "example.com/m/internal/cfg"

func main() { _ = cfg.Mode(); _ = cfg.Config{} }
G
  cat > deploy/charts/concord-foo/values.yaml <<'G'
env:
  CONCORD_FOO_URL: http://x
  # CONCORD_FOO_MODE: fast
secretEnv:
  CONCORD_FOO_TOKEN: {secretName: s, key: k}
G
  : > scripts/env-wiring-allowlist.txt
}
pass() { "$script" "$tmp/m" 2>/dev/null || { echo "check-env-wiring: rejected $1" >&2; "$script" "$tmp/m" || true; exit 1; }; }
fail() { if "$script" "$tmp/m" 2>/dev/null; then echo "check-env-wiring: accepted $1" >&2; exit 1; fi; }

reset
pass "a fully wired chart (set, documented and secret variables; test-only tags ignored)"

reset
sed -i.bak '/FOO_MODE/d' deploy/charts/concord-foo/values.yaml
fail "a variable read with os.Getenv that the chart does not mention"

reset
sed -i.bak '/FOO_URL/d' deploy/charts/concord-foo/values.yaml
fail "a struct-tag variable the chart does not mention"
mkdir -p deploy/gitops/envs/prod
printf 'env:\n  CONCORD_FOO_URL: https://y\n' > deploy/gitops/envs/prod/concord-foo.values.yaml
pass "a variable wired in an environment overlay"

reset
sed -i.bak '/FOO_URL/d' deploy/charts/concord-foo/values.yaml
echo "foo CONCORD_FOO_URL set by the operator" > scripts/env-wiring-allowlist.txt
pass "an allowlisted variable"

reset
echo "foo CONCORD_GONE removed long ago" > scripts/env-wiring-allowlist.txt
fail "a stale allowlist line"

reset
printf '  CONCORD_FOO_URLL: typo\n' >> deploy/charts/concord-foo/values.yaml
fail "a chart setting a variable the binary never reads"

reset
mkdir -p cmd/bar && printf 'package main\n\nfunc main() {}\n' > cmd/bar/main.go
fail "a binary without a chart"
echo "bar * not deployed yet" > scripts/env-wiring-allowlist.txt
pass "a binary without a chart, allowlisted"

reset
# shellcheck disable=SC2016 # backticks are Go struct-tag text, not a command
sed -i.bak 's/`env:"FOO_TOKEN"`/`envPrefix:"FOO_"`/' internal/cfg/cfg.go
fail "envPrefix, which the check cannot resolve"
