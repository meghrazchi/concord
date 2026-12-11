package memory_test

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/invalidation/memory"
	"github.com/meghrazchi/concord/internal/core/model"
)

const grantID = model.OAuthGrantID("ogr_01JE5Z3W3Q8V7K2N4M6P8R0T2V")

func TestOAuthBusDeliversOnItsOwnChannel(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	var oauthCount, credentialCount atomic.Int64
	_, err := bus.OAuth().Subscribe(t.Context(), func(model.OAuthInvalidation) { oauthCount.Add(1) }, func(bool) {})
	require.NoError(t, err)
	_, err = bus.Subscribe(t.Context(), func(model.CredentialInvalidation) { credentialCount.Add(1) }, func(bool) {})
	require.NoError(t, err)

	require.NoError(t, bus.OAuth().Publish(t.Context(), model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: grantID}))
	require.ErrorIs(t, bus.OAuth().Publish(t.Context(), model.OAuthInvalidation{}), model.ErrInvalid)

	assert.Equal(t, int64(1), oauthCount.Load())
	assert.Zero(t, credentialCount.Load(), "the channels do not mix")
}

func TestSetDownTakesBothBusesDownAndTheOAuthBusDownAlone(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	var oauthHealth []bool
	_, err := bus.OAuth().Subscribe(t.Context(), func(model.OAuthInvalidation) {}, func(v bool) { oauthHealth = append(oauthHealth, v) })
	require.NoError(t, err)
	inv := model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: grantID}

	bus.SetDown(true)
	require.ErrorIs(t, bus.OAuth().Publish(t.Context(), inv), model.ErrUnavailable)
	_, err = bus.OAuth().Subscribe(t.Context(), func(model.OAuthInvalidation) {}, func(bool) {})
	require.ErrorIs(t, err, model.ErrUnavailable)
	bus.SetDown(false)
	bus.OAuth().SetDown(true)
	require.ErrorIs(t, bus.OAuth().Publish(t.Context(), inv), model.ErrUnavailable)
	require.NoError(t, bus.Publish(t.Context(), model.CredentialInvalidation{OrgID: orgID}), "the credential bus is up")
	bus.OAuth().SetDown(false)
	assert.Equal(t, []bool{true, false, true, false, true}, oauthHealth)
}
