#!/usr/bin/env bash
# Tests scripts/check-dead-server-tests.sh: a test that keeps a server's
# address and then closes the server is refused; a server closed in
# t.Cleanup or defer, a close without a kept address and non-test files pass.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-dead-server-tests.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
cat >"$t/ok_test.go" <<'GO'
package x
func TestCleanup(t *testing.T) {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	url := srv.URL
	defer srv.Close()
	_ = url
}
func TestCloseWithoutKeptAddress(t *testing.T) {
	m := miniredis.RunT(t)
	m.Close()
}
GO
cat >"$t/dead.go" <<'GO'
package x
func TestDown(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	_ = addr
}
GO
"$check" "$t" || { echo "FAIL: cleanup-closed servers or a non-test file were refused" >&2; exit 1; }
cp "$t/dead.go" "$t/bad_test.go"
if out="$("$check" "$t" 2>&1)"; then echo "FAIL: a closed server whose address was kept passed" >&2; exit 1; fi
grep -q "bad_test.go:5:" <<<"$out" || { echo "FAIL: wrong location: $out" >&2; exit 1; }
cat >"$t/bad_test.go" <<'GO'
package x
func TestDown(t *testing.T) {
	srv := httptest.NewServer(h)
	url := srv.URL
	srv.Close()
	_ = url
}
GO
if out="$("$check" "$t" 2>&1)"; then echo "FAIL: a closed httptest server whose URL was kept passed" >&2; exit 1; fi
grep -q "bad_test.go:5:" <<<"$out" || { echo "FAIL: wrong location: $out" >&2; exit 1; }
# A checkout inside .claude/worktrees (an agent worktree) is still checked:
# the exclusions match only paths under the root, never the root itself.
wt="$t/repo/.claude/worktrees/agent"; mkdir -p "$wt"; cp "$t/bad_test.go" "$wt/bad_test.go"
if out="$("$check" "$wt" 2>&1)"; then echo "FAIL: a worktree root skipped every file" >&2; exit 1; fi
grep -q "bad_test.go:5:" <<<"$out" || { echo "FAIL: wrong location in a worktree: $out" >&2; exit 1; }
echo "ok: check-dead-server-tests"
