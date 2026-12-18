package ctl_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
)

func runDomains(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = ctl.RunIO(t.Context(), append([]string{"domains"}, args...), ctl.IO{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	})
	return code, out.String(), errOut.String()
}

func TestDomainsDisputeOpensADispute(t *testing.T) {
	t.Parallel()
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		body = string(payload)
		if strings.Contains(body, "taken.test") {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"status":400,"reason":"INVALID_ARGUMENT","title":"Invalid","detail":"ten open disputes"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"dsp_1","name":"acme.test","status":"open","created_at":"2026-12-16T09:00:00Z","resolved_at":null,"record":{"purpose":"OWNERSHIP","type":"TXT","name":"_concord.acme.test","value":"concord-verify=tok"}}`)
	}))
	t.Cleanup(srv.Close)
	env := map[string]string{ctl.EnvAPIURL: srv.URL, ctl.EnvAPIKey: apiKey}

	code, out, errOut := runDomains(t, env, "dispute", "--name", "acme.test", "--contact", "ada@acme.test")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "dispute dsp_1 of acme.test is open")
	assert.Contains(t, out, "TXT _concord.acme.test concord-verify=tok")
	assert.JSONEq(t, `{"name":"acme.test","contact":"ada@acme.test"}`, body)

	code, out, errOut = runDomains(t, env, "dispute", "--json", "--name", "acme.test", "--contact", "x")
	require.Equal(t, ctl.ExitOK, code, errOut)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, "dsp_1", decoded["id"])

	code, _, errOut = runDomains(t, env, "dispute", "--name", "taken.test", "--contact", "x")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "INVALID_ARGUMENT")
	assert.NotContains(t, errOut, apiKey)
}

func TestDomainsUsageErrors(t *testing.T) {
	t.Parallel()
	env := map[string]string{ctl.EnvAPIKey: apiKey}
	for name, args := range map[string][]string{
		"no action":      {},
		"unknown action": {"frobnicate"},
		"no name":        {"dispute", "--contact", "x"},
		"no contact":     {"dispute", "--name", "acme.test"},
		"extra argument": {"dispute", "--name", "a.test", "--contact", "x", "more"},
		"bad flag":       {"dispute", "--nope"},
	} {
		code, _, _ := runDomains(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, out, _ := runDomains(t, env, "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "dispute")
	code, _, _ = runDomains(t, env, "dispute", "-h")
	assert.Equal(t, ctl.ExitOK, code)
	code, _, errOut := runDomains(t, map[string]string{}, "dispute", "--name", "a.test", "--contact", "x")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, ctl.EnvAPIKey)
}
