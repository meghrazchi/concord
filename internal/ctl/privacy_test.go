package ctl_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

// privacyAPI answers the audit and export routes of the REST API.
func privacyAPI(t *testing.T) *httptest.Server {
	t.Helper()
	const export = `{"id":"pex_1","subject":"organization","status":"completed","size_bytes":3,"failure_code":null}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := export
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/audit":
			body = `{"data":[{"id":"aud_1","actor_type":"user","actor_id":"usr_1","action":"domain.create","result_reason":"OK","occurred_at":"2026-12-01T09:00:00Z"}],"next_cursor":"next"}`
		case "GET /v1/privacy/exports":
			body = `{"data":[` + export + `],"next_cursor":null}`
		case "GET /v1/privacy/exports/pex_1/download":
			w.Header().Set("Content-Type", "application/zip")
			body = "zip"
		case "POST /v1/privacy/exports", "GET /v1/privacy/exports/pex_1":
			w.Header().Set("Content-Type", "application/json")
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func runWithAPI(t *testing.T, server *httptest.Server, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	env := map[string]string{ctl.EnvAPIKey: toolstest.NewKey(t, authn.KindLive), ctl.EnvAPIURL: server.URL}
	var out, errOut bytes.Buffer
	code = ctl.RunIO(t.Context(), args, ctl.IO{
		Stdout: &out, Stderr: &errOut, HTTPClient: server.Client(),
		LookupEnv: func(name string) (string, bool) { v, ok := env[name]; return v, ok },
	})
	return code, out.String(), errOut.String()
}

func TestAuditAndPrivacyCommands(t *testing.T) {
	t.Parallel()
	server := privacyAPI(t)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"audit", "list", "--action", "domain.", "--from", "2026-12-01T00:00:00Z"}, "domain.create"},
		{[]string{"privacy", "export", "create"}, "pex_1"},
		{[]string{"privacy", "export", "get", "pex_1"}, "completed"},
		{[]string{"privacy", "export", "list"}, "pex_1"},
	} {
		code, stdout, stderr := runWithAPI(t, server, tt.args...)
		require.Equal(t, ctl.ExitOK, code, "%v: %s", tt.args, stderr)
		assert.Contains(t, stdout, tt.want, "%v", tt.args)
	}
}

func TestPrivacyDownloadNeverOverwrites(t *testing.T) {
	t.Parallel()
	server := privacyAPI(t)
	path := filepath.Join(t.TempDir(), "export.zip")
	code, _, stderr := runWithAPI(t, server, "privacy", "export", "download", "--out", path, "pex_1")
	require.Equal(t, ctl.ExitOK, code, stderr)
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "zip", string(written))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	code, _, stderr = runWithAPI(t, server, "privacy", "export", "download", "--out", path, "pex_1")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, stderr, "already exists")
}

func TestAuditAndPrivacyUsageErrors(t *testing.T) {
	t.Parallel()
	server := privacyAPI(t)
	for _, args := range [][]string{
		{"audit"},
		{"audit", "list", "--from", "today"},
		{"privacy"},
		{"privacy", "export", "erase"},
		{"privacy", "export", "download", "pex_1"},
		{"admin", "audit", "list"},
	} {
		code, _, stderr := runWithAPI(t, server, args...)
		assert.Equal(t, ctl.ExitUsage, code, "%v: %s", args, stderr)
	}
}
