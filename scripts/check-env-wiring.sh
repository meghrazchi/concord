#!/usr/bin/env bash
# Fails when a configuration variable a deployed binary reads is not wired
# into its Helm chart, or when a chart sets a variable its binary never reads.
#
# A binary cmd/<name> is deployed by deploy/charts/concord-<name>. The
# variables it reads are the `env:"..."` struct tags (caarlos0/env, prefixed
# with CONCORD_) and the os.Getenv/LookupEnv("CONCORD_...") calls in the
# non-test Go files of every package of this module it depends on. Each one
# must appear in the chart's values.yaml (set, or documented in a comment)
# or in an environment overlay deploy/gitops/envs/*/concord-<name>.values.yaml,
# unless scripts/env-wiring-allowlist.txt lists it with a reason. A binary
# without a chart needs an allowlist line "<name> * <reason>".
#
# Usage: scripts/check-env-wiring.sh [repository root]   (default: this checkout)
#        scripts/check-env-wiring.sh --list <name>        print what cmd/<name> reads
set -euo pipefail

list_only=""
if [[ "${1:-}" == "--list" ]]; then
  [[ $# -eq 2 ]] || { echo "usage: $0 --list <binary>" >&2; exit 2; }
  list_only="$2"
  set --
fi
root="${1:-$(git rev-parse --show-toplevel)}"
root="$(cd "$root" && pwd -P)"
cd "$root"
allowlist="$root/scripts/env-wiring-allowlist.txt"
prefix="CONCORD_"

# vars_read <binary>: sorted variable names cmd/<binary> reads.
vars_read() {
  local bin="$1" dir files dirs
  # Only this module's packages: dependencies outside the repository are
  # never configured through CONCORD_ variables.
  dirs="$(go list -deps -f '{{if not .Standard}}{{.Dir}}{{end}}' "./cmd/$bin" | grep -E "^$root(/|$)" || true)"
  [[ -n "$dirs" ]] || { echo "check-env-wiring: go list found no packages for cmd/$bin" >&2; return 1; }
  while IFS= read -r dir; do
    files="$(find "$dir" -maxdepth 1 -name '*.go' ! -name '*_test.go' -print)"
    [[ -n "$files" ]] || continue
    # envPrefix would change the variable names below; teach this script
    # about it before using it.
    # shellcheck disable=SC2086 # one path per word
    if grep -l 'envPrefix:"' $files >/dev/null 2>&1; then
      echo "check-env-wiring: envPrefix in $dir is not supported by this check; extend it" >&2
      return 1
    fi
    # shellcheck disable=SC2086
    { grep -hoE 'env:"[A-Z0-9_]+' $files | sed "s/^env:\"/$prefix/" || true; }
    # shellcheck disable=SC2086
    { grep -hoE '(Getenv|LookupEnv)\("CONCORD_[A-Z0-9_]+"\)' $files | grep -oE 'CONCORD_[A-Z0-9_]+' || true; }
  done <<<"$dirs" | sort -u
}

if [[ -n "$list_only" ]]; then
  vars_read "$list_only"
  exit 0
fi

# allowed <binary> <var>: listed in the allowlist (exact or "*").
allowed() {
  [[ -f "$allowlist" ]] || return 1
  awk -v b="$1" -v v="$2" '
    /^[[:space:]]*(#|$)/ { next }
    $1 == b && ($2 == v || $2 == "*") { found = 1 }
    END { exit !found }' "$allowlist"
}

status=0
for cmd in cmd/*/; do
  bin="$(basename "$cmd")"
  chart="deploy/charts/concord-$bin"
  if [[ ! -d "$chart" ]]; then
    if ! allowed "$bin" "*"; then
      echo "cmd/$bin has no chart ($chart) and no \"$bin * <reason>\" line in scripts/env-wiring-allowlist.txt" >&2
      status=1
    fi
    continue
  fi
  read_vars="$(vars_read "$bin")" || { status=1; continue; }
  # Where the variables are wired: the chart's values and the overlays.
  sources=("$chart/values.yaml")
  for f in deploy/gitops/envs/*/"concord-$bin".values.yaml; do
    [[ -e "$f" ]] && sources+=("$f")
  done
  mentioned="$(grep -ohE "${prefix}[A-Z0-9_]+" "${sources[@]}" | sort -u)"
  while IFS= read -r v; do
    [[ -n "$v" ]] || continue
    grep -qxF "$v" <<<"$mentioned" && continue
    allowed "$bin" "$v" && continue
    echo "cmd/$bin reads $v, which $chart/values.yaml neither sets nor documents (or allowlist it in scripts/env-wiring-allowlist.txt with a reason)" >&2
    status=1
  done <<<"$read_vars"
  # The reverse: a key set in a values file (env or secretEnv maps, not a
  # comment) that the binary never reads is a typo or a leftover.
  set_vars="$(grep -hE "^[[:space:]]+${prefix}[A-Z0-9_]+:" "${sources[@]}" | sed -E 's/^[[:space:]]+([A-Z0-9_]+):.*/\1/' | sort -u)"
  while IFS= read -r v; do
    [[ -n "$v" ]] || continue
    grep -qxF "$v" <<<"$read_vars" && continue
    echo "$chart sets $v, which cmd/$bin never reads (a typo or a leftover)" >&2
    status=1
  done <<<"$set_vars"
done
# Allowlist entries must still be needed.
if [[ -f "$allowlist" ]]; then
  while read -r bin var _; do
    [[ -z "$bin" || "$bin" == \#* ]] && continue
    [[ -d "cmd/$bin" ]] || { echo "scripts/env-wiring-allowlist.txt: cmd/$bin does not exist" >&2; status=1; continue; }
    [[ "$var" == "*" ]] && continue
    vars_read "$bin" | grep -qxF "$var" || { echo "scripts/env-wiring-allowlist.txt: cmd/$bin no longer reads $var; remove the line" >&2; status=1; }
  done <"$allowlist"
fi
exit "$status"
