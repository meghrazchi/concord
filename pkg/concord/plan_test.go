package concord

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetPlan(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1/plan", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"plan":"starter","limits":{"daily_sends":10000,"mailboxes":10},"usage":{"accepted_today":7,"mailboxes":2}}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	client, err := New("concord_live_key", WithBaseURL(server.URL))
	require.NoError(t, err)

	got, err := client.GetPlan(t.Context())
	require.NoError(t, err)
	assert.Equal(t, &Plan{
		Plan: "starter", Limits: PlanLimits{DailySends: 10000, Mailboxes: 10}, Usage: PlanUsage{AcceptedToday: 7, Mailboxes: 2},
	}, got)
}
