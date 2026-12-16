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

const apiKey = "test-api-key-not-a-secret-value"

// settingsAPI is the REST settings endpoints, recording what it receives.
type settingsAPI struct {
	auth    string
	methods []string
	bodies  []string
}

func (api *settingsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	payload, _ := io.ReadAll(r.Body)
	api.auth = r.Header.Get("Authorization")
	api.methods = append(api.methods, r.Method+" "+r.URL.RequestURI())
	api.bodies = append(api.bodies, string(payload))
	w.Header().Set("Content-Type", "application/json")
	setting := `{"key":"sending.daily_quota","value":500,"source":"organization","editable":true,"range":{}}`
	switch {
	case r.URL.Path == "/v1/settings":
		_, _ = io.WriteString(w, `{"data":[`+setting+`],"next_cursor":null}`)
	case r.Method == http.MethodPatch && strings.Contains(string(payload), "99999"):
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"status":422,"reason":"SETTING_OUT_OF_RANGE","title":"Out of range","detail":"the value of sending.daily_quota must be between 1 and 1000"}`)
	default:
		_, _ = io.WriteString(w, setting)
	}
}

func runSettings(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = ctl.RunIO(t.Context(), append([]string{"settings"}, args...), ctl.IO{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	})
	return code, out.String(), errOut.String()
}

func TestSettingsCommands(t *testing.T) {
	t.Parallel()
	api := &settingsAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	env := map[string]string{ctl.EnvAPIURL: srv.URL, ctl.EnvAPIKey: apiKey}

	code, out, errOut := runSettings(t, env, "list", "--category", "sending")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, "sending.daily_quota = 500 (organization, editable)\n", out)
	assert.Equal(t, "Bearer "+apiKey, api.auth)
	assert.Contains(t, api.methods[0], "category=sending")

	code, out, errOut = runSettings(t, env, "get", "--json", "sending.daily_quota")
	require.Equal(t, ctl.ExitOK, code, errOut)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, "sending.daily_quota", decoded[0]["key"])

	code, _, errOut = runSettings(t, env, "set", "sending.daily_quota", "250")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.JSONEq(t, `{"value":250}`, api.bodies[len(api.bodies)-1], "a number stays a number")
	code, _, errOut = runSettings(t, env, "set", "reports.window", "1h")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.JSONEq(t, `{"value":"1h"}`, api.bodies[len(api.bodies)-1], "text stays text")
	code, _, errOut = runSettings(t, env, "set", "x.flag", "true")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.JSONEq(t, `{"value":true}`, api.bodies[len(api.bodies)-1])

	code, _, errOut = runSettings(t, env, "reset", "sending.daily_quota")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.JSONEq(t, `{"value":null}`, api.bodies[len(api.bodies)-1])
}

func TestSettingsRefusalsAreReported(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(&settingsAPI{})
	t.Cleanup(srv.Close)
	env := map[string]string{ctl.EnvAPIURL: srv.URL, ctl.EnvAPIKey: apiKey}

	code, _, errOut := runSettings(t, env, "set", "sending.daily_quota", "99999")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "SETTING_OUT_OF_RANGE")
	assert.NotContains(t, errOut, apiKey)
}

func TestSettingsUsageErrors(t *testing.T) {
	t.Parallel()
	env := map[string]string{ctl.EnvAPIKey: apiKey}
	for name, args := range map[string][]string{
		"no action":         {},
		"unknown action":    {"frobnicate"},
		"get needs a key":   {"get"},
		"set needs value":   {"set", "sending.daily_quota"},
		"list takes none":   {"list", "extra"},
		"unknown flag":      {"list", "--nope"},
		"too many to set":   {"set", "a", "b", "c"},
		"reset needs a key": {"reset"},
	} {
		code, _, _ := runSettings(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, _, errOut := runSettings(t, map[string]string{}, "list")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, ctl.EnvAPIKey)
	code, out, _ := runSettings(t, env, "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "concordctl settings list")
	code, _, _ = runSettings(t, map[string]string{ctl.EnvAPIKey: apiKey, ctl.EnvAPIURL: "ftp://x"}, "list")
	assert.Equal(t, ctl.ExitUsage, code)
}

func TestSettingsReportsAnUnreachableAPI(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	code, _, errOut := runSettings(t, map[string]string{ctl.EnvAPIURL: url, ctl.EnvAPIKey: apiKey}, "get", "sending.daily_quota")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "cannot be reached")
	assert.NotContains(t, errOut, apiKey)
}
