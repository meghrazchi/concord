package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInvokeDomainsGetReturnsSettings(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.get", `{"domain":"example.com"}`)
	require.False(t, res.IsError, res.Fix)
	domain := asMap(t, res.Content)["domain"].(map[string]any)
	assert.Equal(t, "dom_a", domain["id"])
	assert.Equal(t, "active", domain["status"])
	assert.Equal(t, "direct", domain["dkim_mode"])
	assert.Equal(t, false, domain["tracking_enabled"])
	assert.Equal(t, true, domain["tracking_certificate_ready"])
	assert.NotEmpty(t, domain["verified_at"])

	pending := asMap(t, testEnv.invoke(t, "domains.get", `{"domain":"dom_b"}`).Content)["domain"].(map[string]any)
	assert.NotContains(t, pending, "verified_at", "an unset time is omitted")
}

func TestInvokeDomainsGetErrors(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.get", `{"domain":"nope.example"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.NotFound, res.Reason)

	res = testEnv.invoke(t, "domains.get", `{"domain":"dom_a","extra":1}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)

	noScope := newEnv(t, nil, "send:tx", "audit:write")
	res = noScope.invoke(t, "domains.get", `{"domain":"dom_a"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
}

func TestInvokeDomainsUpdateSettingsDKIMModeNeedsConfirmation(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.update_settings", `{"domain":"example.com","dkim_mode":"delegated"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
	assert.Contains(t, res.Fix, "CONFIRMATION_REQUIRED")
	assert.Empty(t, testEnv.fake.DomainUpdates(), "nothing changes without confirmation")

	res = testEnv.invoke(t, "domains.update_settings", `{"domain":"example.com","dkim_mode":"delegated","confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "delegated", out["domain"].(map[string]any)["dkim_mode"])
	assert.Contains(t, out["next_step"], "domains.get_dns_plan")

	updates := testEnv.fake.DomainUpdates()
	require.Len(t, updates, 1)
	assert.Equal(t, "dom_a", updates[0].GetDomainId())
	assert.Equal(t, corev1.DKIMMode_DKIM_MODE_DELEGATED, updates[0].GetDkimMode())
	assert.Nil(t, updates[0].TrackingEnabled, "an omitted setting is left alone")
}

func TestInvokeDomainsUpdateSettingsTracking(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.update_settings", `{"domain":"example.com","tracking_enabled":true}`)
	require.True(t, res.IsError)
	assert.Contains(t, res.Fix, "CONFIRMATION_REQUIRED", "turning tracking on rewrites links")

	res = testEnv.invoke(t, "domains.update_settings", `{"domain":"example.com","tracking_enabled":true,"confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, true, out["domain"].(map[string]any)["tracking_enabled"])
	assert.NotContains(t, out, "next_step", "only a DKIM mode switch changes the DNS plan")

	res = testEnv.invoke(t, "domains.update_settings", `{"domain":"example.com","tracking_enabled":false}`)
	require.False(t, res.IsError, "turning tracking off needs no confirmation: %s", res.Fix)
	assert.Equal(t, false, asMap(t, res.Content)["domain"].(map[string]any)["tracking_enabled"])
	updates := testEnv.fake.DomainUpdates()
	require.Len(t, updates, 2)
	assert.Nil(t, updates[1].DkimMode)
}

func TestInvokeDomainsUpdateSettingsErrors(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	for name, input := range map[string]string{
		"no setting":      `{"domain":"example.com"}`,
		"unknown mode":    `{"domain":"example.com","dkim_mode":"hybrid","confirm":true}`,
		"unknown field":   `{"domain":"example.com","paused":true}`,
		"missing domain":  `{"tracking_enabled":false}`,
		"mode wrong type": `{"domain":"example.com","dkim_mode":1,"confirm":true}`,
	} {
		res := testEnv.invoke(t, "domains.update_settings", input)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}
	assert.Empty(t, testEnv.fake.DomainUpdates())

	res := testEnv.invoke(t, "domains.update_settings", `{"domain":"example.org","tracking_enabled":true,"confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.TrackingNotReady, res.Reason, "the core refuses tracking without a certificate")

	res = testEnv.invoke(t, "domains.update_settings", `{"domain":"nope.example","tracking_enabled":false}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.NotFound, res.Reason)

	readOnly := newEnv(t, nil, "dns:read", "audit:write")
	res = readOnly.invoke(t, "domains.update_settings", `{"domain":"dom_a","tracking_enabled":false}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Empty(t, readOnly.fake.DomainUpdates())
}

func TestInvokeSendPassesTracking(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		tracking string
		want     *bool
	}{
		"omitted": {tracking: "", want: nil},
		"on":      {tracking: `,"tracking":true`, want: new(true)},
		"off":     {tracking: `,"tracking":false`, want: new(false)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testEnv := newEnv(t, nil)
			res := testEnv.invoke(t, "send.transactional",
				`{"from":"app@example.com","to":["a@example.net"],"subject":"hi","text":"hi","idempotency_key":"k1"`+tc.tracking+`}`)
			require.False(t, res.IsError, res.Fix)
			sends := testEnv.fake.Sends()
			require.Len(t, sends, 1)
			assert.Equal(t, tc.want, sends[0].Tracking)
		})
	}
}

func TestInvokeDomainsUpdateSettingsSetsBIMI(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.update_settings",
		`{"domain":"example.com","bimi_logo_url":"https://brand.example.com/logo.svg","bimi_certificate_url":"https://brand.example.com/vmc.pem"}`)
	require.False(t, res.IsError, res.Fix)
	domain := asMap(t, res.Content)["domain"].(map[string]any)
	assert.Equal(t, "https://brand.example.com/logo.svg", domain["bimi_logo_url"])
	assert.Equal(t, "https://brand.example.com/vmc.pem", domain["bimi_certificate_url"])
	updates := testEnv.fake.DomainUpdates()
	require.Len(t, updates, 1, "BIMI needs no confirmation: nothing is published by the call")
	assert.Equal(t, "https://brand.example.com/logo.svg", updates[0].GetBimiLogoUrl())
	assert.Nil(t, updates[0].TrackingEnabled)

	res = testEnv.invoke(t, "domains.update_settings", `{"domain":"example.com","bimi_logo_url":""}`)
	require.False(t, res.IsError, res.Fix)
	updates = testEnv.fake.DomainUpdates()
	require.NotNil(t, updates[1].BimiLogoUrl, "an empty string is sent: it removes the logo")
	assert.Empty(t, updates[1].GetBimiLogoUrl())

	res = testEnv.invoke(t, "domains.get", `{"domain":"example.com"}`)
	require.False(t, res.IsError, res.Fix)
	assert.Contains(t, asMap(t, res.Content)["domain"], "bimi_logo_url")
}
