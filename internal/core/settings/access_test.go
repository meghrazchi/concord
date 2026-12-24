package settings_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/clientip"
)

func TestAccessRulesDefaultToASecondFactorAndAnyAddress(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	rules, err := fix.svc.AccessRules(t.Context(), fix.org.ID)
	require.NoError(t, err)
	assert.True(t, rules.RequireMFA)
	assert.False(t, rules.RequireSSO)
	assert.Empty(t, rules.AllowedNetworks)
}

func TestTheAllowlistIsNormalisedAndCannotLockOutItsAuthor(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := clientip.With(t.Context(), "198.51.100.7")
	owner := fix.owner(fix.org)

	_, err := fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyIPAllowlist, Value: "203.0.113.0/24"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyIPAllowlist, Value: "not-an-address"})
	require.ErrorIs(t, err, model.ErrInvalid)

	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyIPAllowlist, Value: " 198.51.100.9/24, 2001:db8::1 "})
	require.NoError(t, err)
	rules, err := fix.svc.AccessRules(t.Context(), fix.org.ID)
	require.NoError(t, err)
	assert.Equal(t, "198.51.100.0/24,2001:db8::1/128", model.FormatNetworks(rules.AllowedNetworks))

	// Staff may repair a list from anywhere.
	_, err = fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: settings.KeyIPAllowlist, Value: model.AnyNetwork, Reason: "locked out", Ticket: "SUP-9",
	})
	require.NoError(t, err)
	rules, err = fix.svc.AccessRules(t.Context(), fix.org.ID)
	require.NoError(t, err)
	assert.Empty(t, rules.AllowedNetworks)
}

func TestSecurityTogglesAreTheOwnersToSet(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	owner := fix.owner(fix.org)
	for key, value := range map[string]bool{settings.KeyMFARequired: false, settings.KeySSORequired: true} {
		_, err := fix.svc.Update(t.Context(), owner, settings.UpdateInput{Key: key, Value: value})
		require.NoError(t, err, key)
	}
	rules, err := fix.svc.AccessRules(t.Context(), fix.org.ID)
	require.NoError(t, err)
	assert.False(t, rules.RequireMFA)
	assert.True(t, rules.RequireSSO)
}
