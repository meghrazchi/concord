#!/usr/bin/env bash
# Runs every Fuzz* target for FUZZTIME (default 20s). A real finding always
# writes its input to <pkg>/testdata/fuzz/<target>/ and fails at once. A
# failure that writes nothing is the fuzzing engine itself (for example
# "context deadline exceeded" when a worker is slow to stop on a busy
# runner): that target is retried once and only fails if it fails again.
# FUZZ_PKGS limits the run (default ./...).
# FUZZ_BUDGET (for example 75m) is the total fuzzing time instead: it is split
# evenly across the targets found, at least FUZZ_MIN_SECONDS (default 10) each,
# so adding a target never pushes the run past its job's timeout. FUZZ_MAX_SECONDS
# (optional) caps each target's share, so a run with few targets stays short.
set -euo pipefail
# FUZZ_GO runs the fuzzing (tests substitute a fake); listing uses go.
go="${FUZZ_GO:-go}"
failed=()
log="$(mktemp)"
trap 'rm -f "$log"' EXIT

seconds() { # 90s, 15m, 2h or a bare number of seconds
  local v="$1"
  case "$v" in
    *h) echo $(( ${v%h} * 3600 )) ;;
    *m) echo $(( ${v%m} * 60 )) ;;
    *s) echo "${v%s}" ;;
    *[!0-9]*|'') echo "fuzz: cannot read duration '$v' (use 90s, 15m or 2h)" >&2; return 1 ;;
    *) echo "$v" ;;
  esac
}

targets=()
# shellcheck disable=SC2086 # FUZZ_PKGS is a space-separated list of patterns
for pkg in $(go list ${FUZZ_PKGS:-./...}); do
  for f in $(go test -list '^Fuzz' "$pkg" 2>/dev/null | grep '^Fuzz' || true); do
    targets+=("$pkg $f")
  done
done

if [[ -n "${FUZZ_BUDGET:-}" ]]; then
  budget="$(seconds "$FUZZ_BUDGET")"
  min="${FUZZ_MIN_SECONDS:-10}"
  per=$(( ${#targets[@]} ? budget / ${#targets[@]} : budget ))
  max="${FUZZ_MAX_SECONDS:-}"
  [[ -n "$max" ]] && (( per > max )) && per="$max"
  (( per < min )) && per="$min"
  fuzztime="${per}s"
  echo ">> fuzz: ${#targets[@]} targets, budget ${budget}s, ${fuzztime} each"
else
  fuzztime="${FUZZTIME:-20s}"
fi

corpus_count() { { find "$1/testdata/fuzz/$2" -type f 2>/dev/null || true; } | wc -l | tr -d ' '; }

for t in "${targets[@]+"${targets[@]}"}"; do
  pkg="${t% *}"; f="${t#* }"
  dir="$(go list -f '{{.Dir}}' "$pkg")"
  for attempt in 1 2 3; do
    echo ">> $pkg $f (attempt $attempt)"
    before="$(corpus_count "$dir" "$f")"
    # A retry after an engine timeout runs fewer workers: the timeout comes
    # from workers that cannot stop in time on a loaded machine.
    parallel=()
    ((attempt == 1)) || parallel=(-parallel=2)
    if "$go" test -run='^$' -fuzz="^$f\$" -fuzztime="$fuzztime" "${parallel[@]+"${parallel[@]}"}" "$pkg" 2>&1 | tee "$log"; then
      break
    fi
    if [[ "$(corpus_count "$dir" "$f")" != "$before" ]]; then
      echo "!! $f found a failing input; it is saved under $dir/testdata/fuzz/$f" >&2
      failed+=("$pkg $f"); break
    fi
    # Retry only the engine's own timeout; any other failure is a finding
    # (for example a failing f.Add seed, which saves no file).
    if [[ $attempt -eq 3 ]] || ! grep -q 'context deadline exceeded' "$log"; then
      failed+=("$pkg $f"); break
    fi
    echo ">> $f hit a fuzzing engine timeout without a finding; retrying with fewer workers"
  done
done

if ((${#failed[@]})); then
  printf '!! fuzz failed: %s\n' "${failed[@]}" >&2
  exit 1
fi
