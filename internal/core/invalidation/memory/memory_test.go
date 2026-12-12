package memory_test

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/invalidation/memory"
	"github.com/meghrazchi/concord/internal/core/model"
)

const (
	orgID  = model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	credID = model.CredentialID("key_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
)

func TestPublishReachesEverySubscriberUntilItCloses(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	var first, second atomic.Int64
	subFirst, err := bus.Subscribe(t.Context(), func(model.CredentialInvalidation) { first.Add(1) }, func(bool) {})
	require.NoError(t, err)
	_, err = bus.Subscribe(t.Context(), func(model.CredentialInvalidation) { second.Add(1) }, func(bool) {})
	require.NoError(t, err)

	inv := model.CredentialInvalidation{OrgID: orgID, CredentialID: credID}
	require.NoError(t, bus.Publish(t.Context(), inv))
	require.NoError(t, subFirst.Close())
	require.NoError(t, bus.Publish(t.Context(), inv))

	assert.Equal(t, int64(1), first.Load())
	assert.Equal(t, int64(2), second.Load())
}

func TestPublishRejectsAnInvalidMessage(t *testing.T) {
	t.Parallel()
	require.ErrorIs(t, memory.New().Publish(t.Context(), model.CredentialInvalidation{}), model.ErrInvalid)
}

func TestSubscribeReportsHealthyAndAnOutageReportsBothWays(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	var calls []bool
	_, err := bus.Subscribe(t.Context(), func(model.CredentialInvalidation) {}, func(v bool) { calls = append(calls, v) })
	require.NoError(t, err)

	bus.SetDown(true)
	bus.SetDown(false)
	assert.Equal(t, []bool{true, false, true}, calls)
}

func TestDownBusRefusesPublishAndSubscribe(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	bus.SetDown(true)
	require.ErrorIs(t, bus.Publish(t.Context(), model.CredentialInvalidation{OrgID: orgID}), model.ErrUnavailable)
	_, err := bus.Subscribe(t.Context(), func(model.CredentialInvalidation) {}, func(bool) {})
	require.ErrorIs(t, err, model.ErrUnavailable)
}
