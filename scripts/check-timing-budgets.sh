#!/usr/bin/env bash
# A sub-second wall-clock assertion in a test fails by chance when the run
# is slower than the machine it was tuned on: CI runs every test under the
# race detector (2 to 20 times slower) on shared runners. Each such
# assertion must either scale its bound with testtiming.Scale (a CPU budget)
# or carry a "// timing: <reason>" comment saying why the bound does not
# depend on CPU speed (it waits on a timer, it is a lower bound, it compares
# stored timestamps).
# A measured latency or percentile (p50, p99, latency) compared against any
# bound, whole seconds or a named constant included, is such an assertion too.
# Usage: scripts/check-timing-budgets.sh [repo root]
set -euo pipefail
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$root"
bad=0
while IFS= read -r hit; do
  [[ -n "$hit" ]] || continue
  echo "$hit" >&2
  bad=1
done < <(git ls-files '*_test.go' | xargs grep -nE '(Less|LessOrEqual|Greater|GreaterOrEqual|InDelta|WithinDuration)\(.*(Milli|Micro|Nano)second|(Less|LessOrEqual)\([a-z]+, *(p[0-9]{2}|[A-Za-z]*[Ll]atenc[a-z]*)\b' 2>/dev/null |
  grep -vE 'testtiming\.Scale\(|// timing: [^ ]' |
  sed 's/$/  <- sub-second wall-clock assertion: use testtiming.Scale, or add "\/\/ timing: <why load cannot break it>"/' || true)
exit "$bad"
