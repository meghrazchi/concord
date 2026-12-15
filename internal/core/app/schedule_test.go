package app_test

import (
	"io"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

const testSchedulerToken = "scheduler-service-token-0123456789abcd"

// claim calls ClaimDueSchedules with token.
func claim(t *testing.T, srv *httptest.Server, token string) error {
	t.Helper()
	req := connect.NewRequest(&corev1.ClaimDueSchedulesRequest{Limit: 1})
	authn.SetBearerToken(req.Header(), token)
	_, err := corev1connect.NewSchedulerServiceClient(srv.Client(), srv.URL).ClaimDueSchedules(t.Context(), req)
	return err
}

// TestSchedulerWired: with CONCORD_SCHEDULER_TOKEN SchedulerService answers
// that token only, and the tenant ScheduleService answers tenant keys.
func TestSchedulerWired(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.SchedulerToken = testSchedulerToken
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	require.NoError(t, claim(t, srv, testSchedulerToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(claim(t, srv, seedKey)), "a tenant key cannot claim schedules")

	tenant := corev1connect.NewScheduleServiceClient(srv.Client(), srv.URL)
	_, err := tenant.ListSchedules(t.Context(), bearer(&corev1.ListSchedulesRequest{}))
	require.NoError(t, err)
	req := connect.NewRequest(&corev1.ListSchedulesRequest{})
	authn.SetBearerToken(req.Header(), testSchedulerToken)
	_, err = tenant.ListSchedules(t.Context(), req)
	require.Error(t, err, "the scheduler token opens no tenant service")
}

func TestSchedulerOffWithoutToken(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(claim(t, srv, testSchedulerToken)))
}

func TestSchedulerConfigValidation(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*app.Config){
		"short":         func(c *app.Config) { c.SchedulerToken = "short" },
		"worker shared": func(c *app.Config) { c.SchedulerToken, c.WorkerToken = testSchedulerToken, testSchedulerToken },
		"inbox shared":  func(c *app.Config) { c.SchedulerToken, c.InboxToken = testSchedulerToken, testSchedulerToken },
	} {
		cfg := memoryConfig()
		cfg.TransportDriver = "smtp"
		mod(&cfg)
		err := cfg.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "CONCORD_SCHEDULER_TOKEN", name)
		assert.NotContains(t, err.Error(), testSchedulerToken, name)
	}
	cfg := memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.SchedulerToken = testSchedulerToken
	require.NoError(t, cfg.Validate())
}
