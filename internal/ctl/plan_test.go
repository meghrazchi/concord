package ctl_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
)

func TestPlanShow(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer concord_live_key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"plan":"","limits":{"daily_sends":500},"usage":{"accepted_today":3,"mailboxes":1}}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	run := func(key string, args ...string) (int, string) {
		var out bytes.Buffer
		env := map[string]string{"CONCORD_API_KEY": key, "CONCORD_API_URL": server.URL}
		code := ctl.RunIO(t.Context(), args, ctl.IO{Stdout: &out, Stderr: &out, LookupEnv: func(name string) (string, bool) {
			value, ok := env[name]
			return value, ok
		}})
		return code, out.String()
	}

	code, out := run("concord_live_key", "plan", "show")
	require.Equal(t, ctl.ExitOK, code, out)
	assert.Contains(t, out, "plan: none")
	assert.Contains(t, out, "recipients today: 3 of 500")
	assert.Contains(t, out, "mailboxes: 1 of unlimited")

	code, out = run("concord_live_key", "plan", "show", "--json")
	require.Equal(t, ctl.ExitOK, code, out)
	assert.Contains(t, out, `"accepted_today": 3`)

	code, out = run("concord_live_other", "plan", "show")
	assert.Equal(t, ctl.ExitError, code, out)
	for _, args := range [][]string{{"plan"}, {"plan", "nope"}, {"plan", "show", "extra"}} {
		code, out = run("concord_live_key", args...)
		assert.Equal(t, ctl.ExitUsage, code, out)
	}
}
