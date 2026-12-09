package memory_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/repstore/memory"
)

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunReputationStoreSuite(t, func(*testing.T) (ports.ReputationStore, ports.ReputationStore) {
		s := memory.New()
		return s, s
	})
}

func TestUnavailableAndCanceled(t *testing.T) {
	t.Parallel()
	store := memory.New()
	org := model.NewOrgID(model.UUID{1})
	subj := model.OrgSubject(org, model.StreamTransactional)
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	store.SetUnavailable(true)
	ctx := t.Context()
	require.ErrorIs(t, store.AddOutcomes(ctx, subj, now, model.OutcomeCounts{}), model.ErrUnavailable)
	_, err := store.Counts(ctx, subj, now, time.Hour)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.GetBreaker(ctx, subj)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, _, err = store.SwapBreaker(ctx, model.ClosedBreaker(subj))
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.ListBreakers(ctx, org)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.DueBreakers(ctx, now, 1)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, _, err = store.AdmitVolume(ctx, org, now, 1, 0)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.HourlyVolumes(ctx, org, now.Add(-time.Hour), now)
	require.ErrorIs(t, err, model.ErrUnavailable)
	store.SetUnavailable(false)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.GetBreaker(canceled, subj)
	require.ErrorIs(t, err, context.Canceled)
}

func TestBucketsExpire(t *testing.T) {
	t.Parallel()
	store := memory.New()
	org := model.NewOrgID(model.UUID{1})
	subj := model.OrgSubject(org, model.StreamTransactional)
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	ctx := t.Context()
	// Enough calls to trigger the periodic sweep.
	for i := range 1100 {
		require.NoError(t, store.AddOutcomes(ctx, subj, now.Add(time.Duration(i)*time.Minute), model.OutcomeCounts{Delivered: 1}))
		_, _, err := store.AdmitVolume(ctx, org, now.Add(time.Duration(i)*time.Minute), 1, 0)
		require.NoError(t, err)
	}
	end := now.Add(1100 * time.Minute)
	c, err := store.Counts(ctx, subj, end, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, int64(59), c.Delivered, "the current minute is empty")
	v, err := store.HourlyVolumes(ctx, org, now, now.Add(2*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []int64{60, 60}, v)
}
