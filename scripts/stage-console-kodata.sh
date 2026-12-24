#!/usr/bin/env bash
# Puts the web builds where ko packs them into the console images
# (ADR-007 addendum "serving the static exports in the cluster").
#
#   web/        -> cmd/console/kodata/        organization console and webmail
#   web-staff/  -> cmd/staff-console/kodata/  staff console
#
# Each kodata/ gets site/ (the export's out/) and headers.json (its
# csp/headers.json), which internal/consoleserver reads at start. The
# directories are not committed. The images carry exactly the staged copy,
# and ko packs it once for every platform.
#
# Usage: scripts/stage-console-kodata.sh [--build] [repository root]
#          copy the existing builds (fails when one is missing or incomplete)
#        --build        run "pnpm install --frozen-lockfile && pnpm build" in web/ and web-staff/ first
#        scripts/stage-console-kodata.sh --check [repository root]
#          verify both kodata directories are staged and complete, for the step
#          that runs ko: an image built without the export would only fail at start
set -euo pipefail

mode=stage
build=0
while [[ "${1:-}" == --* ]]; do
  case "$1" in
    --build) build=1 ;;
    --check) mode=check ;;
    *) echo "stage-console-kodata: unknown option $1" >&2; exit 2 ;;
  esac
  shift
done
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"

# <web directory>:<cmd directory>
sites=(web:console web-staff:staff-console)

# require_export: the files internal/consoleserver refuses to start without.
require_export() { # <out dir> <headers.json> <label>
  local out="$1" headers="$2" label="$3" f
  for f in "$out/index.html" "$out/404.html" "$headers"; do
    [[ -s "$f" ]] || { echo "stage-console-kodata: $label: $f is missing or empty (run the web build first)" >&2; return 1; }
  done
}

status=0
for pair in "${sites[@]}"; do
  web="${pair%%:*}"
  cmd="${pair##*:}"
  kodata="$root/cmd/$cmd/kodata"
  if [[ "$mode" == check ]]; then
    require_export "$kodata/site" "$kodata/headers.json" "cmd/$cmd/kodata" || status=1
    continue
  fi
  if [[ "$build" == 1 ]]; then
    (cd "$root/$web" && pnpm install --frozen-lockfile && pnpm build)
  fi
  require_export "$root/$web/out" "$root/$web/csp/headers.json" "$web" || { status=1; continue; }
  rm -rf "$kodata"
  mkdir -p "$kodata"
  cp -R "$root/$web/out" "$kodata/site"
  cp "$root/$web/csp/headers.json" "$kodata/headers.json"
  # The image carries exactly the build's output.
  diff -r "$root/$web/out" "$kodata/site" >/dev/null
  cmp -s "$root/$web/csp/headers.json" "$kodata/headers.json"
  echo "stage-console-kodata: $web -> cmd/$cmd/kodata"
done
exit "$status"
