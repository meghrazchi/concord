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
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

const testAdminToken = "admin-service-token-0123456789abcdef"

func suspend(t *testing.T, srv *httptest.Server, token, orgID string) error {
	t.Helper()
	req := connect.NewRequest(&corev1.SuspendOrganizationRequest{OrgId: orgID, Code: corev1.SuspensionCode_SUSPENSION_CODE_ABUSE})
	req.Header().Set("Authorization", "Bearer "+token)
	_, err := corev1connect.NewAdminServiceClient(srv.Client(), srv.URL).SuspendOrganization(t.Context(), req)
	return err
}

// TestAdminServiceWired: with CONCORD_ADMIN_TOKEN staff can suspend an
// organization, and its key stops authenticating on the same call; no other
// token or tenant key opens AdminService.
func TestAdminServiceWired(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.AdminToken = testAdminToken
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	seeded, err := core.Credentials.Authenticate(t.Context(), seedKey)
	require.NoError(t, err)
	orgID := string(seeded.OrgID)

	for name, token := range map[string]string{"tenant key": seedKey, "none": "", "worker token": testRelayToken} {
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(suspend(t, srv, token, orgID)), name)
	}
	_, err = core.Credentials.Authenticate(t.Context(), seedKey)
	require.NoError(t, err, "refused calls suspend nothing")

	require.NoError(t, suspend(t, srv, testAdminToken, orgID))
	_, err = core.Credentials.Authenticate(t.Context(), seedKey)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the suspension ends the cached authentication")
}

func TestAdminServiceOffWithoutToken(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(suspend(t, srv, testAdminToken, "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A")))
}

func TestAdminTokenValidation(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*app.Config){
		"short":         func(c *app.Config) { c.AdminToken = "short" },
		"worker shared": func(c *app.Config) { c.AdminToken, c.WorkerToken = testAdminToken, testAdminToken },
		"inbox shared":  func(c *app.Config) { c.AdminToken, c.InboxToken = testAdminToken, testAdminToken },
		"relay shared":  func(c *app.Config) { c.AdminToken, c.RelayToken = testAdminToken, testAdminToken },
	} {
		cfg := memoryConfig()
		cfg.TransportDriver = "smtp"
		mod(&cfg)
		err := cfg.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "CONCORD_ADMIN_TOKEN", name)
		assert.NotContains(t, err.Error(), testAdminToken, name)
	}
	cfg := memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.AdminToken = testAdminToken
	require.NoError(t, cfg.Validate())
}

func TestOrganizationPurgeLoopFollowsTheSwitch(t *testing.T) {
	t.Parallel()
	off := memoryConfig()
	core, _ := wired(t, off)
	assert.Nil(t, core.OrgPurger)

	on := memoryConfig()
	on.OrgPurge = true
	core, _ = wired(t, on)
	assert.NotNil(t, core.OrgPurger, "the organization purge job runs when CONCORD_ORG_PURGE is on")
}
