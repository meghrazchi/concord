#!/usr/bin/env bash
# Runs every Fuzz* target for FUZZTIME (default 20s). A real finding always
# writes its input to <pkg>/testdata/fuzz/<target>/ and fails at once. A
# failure that writes nothing is the fuzzing engine itself (for example
# "context deadline exceeded" when a worker is slow to stop on a busy
# runner): that target is retried once and only fails if it fails again.
# FUZZ_PKGS limits the run (default ./...).
set -euo pipefail
fuzztime="${FUZZTIME:-20s}"
failed=()
log="$(mktemp)"
trap 'rm -f "$log"' EXIT

corpus_count() { { find "$1/testdata/fuzz/$2" -type f 2>/dev/null || true; } | wc -l | tr -d ' '; }

# shellcheck disable=SC2086 # FUZZ_PKGS is a space-separated list of patterns
for pkg in $(go list ${FUZZ_PKGS:-./...}); do
  dir="$(go list -f '{{.Dir}}' "$pkg")"
  for f in $(go test -list '^Fuzz' "$pkg" 2>/dev/null | grep '^Fuzz' || true); do
    for attempt in 1 2; do
      echo ">> $pkg $f (attempt $attempt)"
      before="$(corpus_count "$dir" "$f")"
      if go test -run='^$' -fuzz="^$f\$" -fuzztime="$fuzztime" "$pkg" 2>&1 | tee "$log"; then
        break
      fi
      if [[ "$(corpus_count "$dir" "$f")" != "$before" ]]; then
        echo "!! $f found a failing input; it is saved under $dir/testdata/fuzz/$f" >&2
        failed+=("$pkg $f"); break
      fi
      # Retry only the engine's own timeout; any other failure is a finding
      # (for example a failing f.Add seed, which saves no file).
      if [[ $attempt -eq 2 ]] || ! grep -q 'context deadline exceeded' "$log"; then
        failed+=("$pkg $f"); break
      fi
      echo ">> $f hit a fuzzing engine timeout without a finding; retrying once"
    done
  done
done

if ((${#failed[@]})); then
  printf '!! fuzz failed: %s\n' "${failed[@]}" >&2
  exit 1
fi
