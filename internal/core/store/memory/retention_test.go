package memory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/memory"
)

// retentionSetter is the memory driver's SetTxBodyPurgeDays.
type retentionSetter interface {
	SetTxBodyPurgeDays(ctx context.Context, orgID model.OrgID, days int) error
}

func setTxDays(t *testing.T, s ports.Stores, orgID model.OrgID, days int) {
	t.Helper()
	r, ok := s.Retention.(retentionSetter)
	require.True(t, ok, "the memory store sets the retention")
	require.NoError(t, r.SetTxBodyPurgeDays(t.Context(), orgID, days))
}

func TestRetentionStorePerOrganization(t *testing.T) {
	t.Parallel()
	porttest.RunRetentionStoreSuite(t, factory, setTxDays)
}

func TestSetTxBodyPurgeDays(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New()
	org := model.Organization{ID: "org_a", Slug: "a", CreatedAt: time.Unix(1, 0)}
	require.NoError(t, store.CreateOrganization(ctx, org))
	now := time.Unix(1, 0).Add(10 * 24 * time.Hour)
	msg := model.Message{
		ID: "msg_a", OrgID: org.ID, Stream: model.StreamTransactional, BlobKey: "mime/a.eml", CreatedAt: time.Unix(1, 0),
	}
	require.NoError(t, store.CreateMessage(ctx, org.ID, msg))
	listed := func() int {
		cs, err := store.ListPurgeableBodies(ctx, now, 10)
		require.NoError(t, err)
		return len(cs)
	}
	assert.Zero(t, listed(), "the default retention is 30 days")

	require.ErrorIs(t, store.SetTxBodyPurgeDays(ctx, "org_missing", 5), model.ErrNotFound)
	require.ErrorIs(t, store.SetTxBodyPurgeDays(ctx, org.ID, -1), model.ErrInvalid)
	require.ErrorIs(t, store.SetTxBodyPurgeDays(ctx, org.ID, model.MaxBodyRetentionDays+1), model.ErrInvalid)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.SetTxBodyPurgeDays(canceled, org.ID, 5), context.Canceled)
	_, err := store.ListPurgeableBodies(canceled, now, 10)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, store.MarkBodyPurged(canceled, org.ID, msg.ID, msg.BlobKey, now), context.Canceled)

	errRollback := errors.New("rollback")
	require.ErrorIs(t, store.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		r, ok := tx.Retention.(retentionSetter)
		require.True(t, ok)
		require.NoError(t, r.SetTxBodyPurgeDays(ctx, org.ID, 5))
		return errRollback
	}), errRollback)
	assert.Zero(t, listed(), "a rolled-back transaction keeps the retention")

	require.NoError(t, store.SetTxBodyPurgeDays(ctx, org.ID, 5))
	assert.Equal(t, 1, listed())
}
