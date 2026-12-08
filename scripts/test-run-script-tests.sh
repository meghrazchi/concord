#!/usr/bin/env bash
# Tests scripts/run-script-tests.sh: a test that changes the real repository
# fails the run even when it passes itself, a test that only uses a
# throwaway repository passes without touching the repository GIT_DIR names
# (as inside a git hook), and a failing test fails the run. Only the first
# case touches the repository, and that is a throwaway copy.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
# The runner guards the repository it lives in. A copy in a throwaway
# repository plays "the real repository", so this test never touches the
# real one (a probe branch there showed up in other preflights running at
# the same time, as an escaped test).
root="$tmp/repo"
git -c init.defaultBranch=develop init -q "$root"
mkdir -p "$root/scripts"
cp "$here/run-script-tests.sh" "$root/scripts/"
git -C "$root" add scripts
git -C "$root" -c user.name=t -c user.email=t@example.invalid commit -q -m runner
runner="$root/scripts/run-script-tests.sh"
branch="script-test-probe"
cleanup() {
  git -C "$root" branch -q -D "$branch" 2>/dev/null || true
  git -C "$root" config --unset core.scriptTestProbe 2>/dev/null || true
  git -C "$root" config --remove-section "branch.$branch" 2>/dev/null || true
}
mkdir -p "$tmp/t"
cat > "$tmp/t/test-escapes.sh" <<SH
#!/usr/bin/env bash
git -C "$root" branch -q "$branch"
SH
if "$runner" "$tmp/t/test-escapes.sh" 2>/dev/null; then
  echo "run-script-tests: a test that changed the real repository passed" >&2; exit 1
fi
cleanup

# A core setting is what breaks every worktree (core.bare, core.hooksPath).
cat > "$tmp/t/test-core.sh" <<SH
#!/usr/bin/env bash
git -C "$root" config core.scriptTestProbe true
SH
chmod +x "$tmp/t/test-core.sh"
if "$runner" "$tmp/t/test-core.sh" 2>/dev/null; then
  echo "run-script-tests: a test that changed a core setting passed" >&2; exit 1
fi
cleanup

# Other worktrees set branch upstreams while tests run: not a test's doing.
cat > "$tmp/t/test-upstream.sh" <<SH
#!/usr/bin/env bash
git -C "$root" config "branch.$branch.remote" origin
SH
chmod +x "$tmp/t/test-upstream.sh"
"$runner" "$tmp/t/test-upstream.sh" >/dev/null 2>&1 \
  || { echo "run-script-tests: another worktree's branch config failed the run" >&2; exit 1; }
cleanup
cat > "$tmp/t/test-throwaway.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
d="$(mktemp -d)"; trap 'rm -rf "$d"' EXIT
cd "$d"
git -c init.defaultBranch=main init -q
git -c user.name=t -c user.email=t@example.invalid commit -q --allow-empty -m probe
git switch -q -c feature/probe
SH
printf '#!/usr/bin/env bash\nexit 1\n' > "$tmp/t/test-fails.sh"
chmod +x "$tmp"/t/test-*.sh

# GIT_DIR names a sentinel repository, as a hook names the real one: the
# runner must keep the test away from it.
sentinel="$tmp/sentinel"
git -c init.defaultBranch=main init -q "$sentinel"
git -C "$sentinel" -c user.name=t -c user.email=t@example.invalid commit -q --allow-empty -m sentinel
state() { git -C "$sentinel" for-each-ref; git -C "$sentinel" config --list --local; }
want="$(state)"
GIT_DIR="$sentinel/.git" "$runner" "$tmp/t/test-throwaway.sh" \
  || { echo "run-script-tests: a throwaway-repository test under GIT_DIR failed" >&2; exit 1; }
[[ "$(state)" == "$want" ]] || { echo "run-script-tests: a test changed the repository GIT_DIR named" >&2; exit 1; }
if "$runner" "$tmp/t/test-fails.sh" 2>/dev/null; then
  echo "run-script-tests: a failing test passed" >&2; exit 1
fi
echo "run-script-tests: ok"
