package porttest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// TxBodyPurgeDaysSetter sets an organization's transactional body
// retention (organizations.tx_body_purge_days), which no port writes yet;
// each driver test supplies its own.
type TxBodyPurgeDaysSetter func(t *testing.T, s ports.Stores, orgID model.OrgID, days int)

// daysAgo returns base minus n days of 24 hours.
func daysAgo(n int) time.Time { return base.Add(-time.Duration(n) * 24 * time.Hour) }

// bodyMessage stores a message of org with a body, created n days before
// base, whose recipients are all in status.
func bodyMessage(t *testing.T, s ports.Stores, org model.OrgID, stream model.Stream, n int, status model.RecipientStatus) model.Message {
	t.Helper()
	m := newMessage(t, org)
	m.Stream, m.CreatedAt, m.BlobKey = stream, daysAgo(n), "mime/"+string(m.ID)+".eml"
	for i := range m.Recipients {
		m.Recipients[i].Status = status
	}
	require.NoError(t, s.Messages.CreateMessage(t.Context(), org, m))
	return m
}

// purgeIDs lists the purgeable bodies at now and returns their message IDs
// in order.
func purgeIDs(ctx context.Context, t *testing.T, r ports.RetentionStore, now time.Time, limit int) []model.MessageID {
	t.Helper()
	cs, err := r.ListPurgeableBodies(ctx, now, limit)
	require.NoError(t, err)
	ids := make([]model.MessageID, len(cs))
	for i, c := range cs {
		ids[i] = c.MessageID
	}
	return ids
}

// RunRetentionStoreSuite exercises a ports.RetentionStore: which bodies are
// due (retention per stream, waiting recipients, the 90-day ceiling), the
// order and bound of a listing, idempotent marking, and tenant isolation.
// With setDays it also checks the per-organization retention; RunAll runs
// it without.
func RunRetentionStoreSuite(t *testing.T, newDriver TxFactory, setDays TxBodyPurgeDaysSetter) {
	t.Helper()
	newStores := func(t *testing.T) ports.Stores {
		t.Helper()
		s, _ := newDriver(t)
		return s
	}
	retentionListCases(t, newStores)
	retentionMarkCases(t, newStores)
	retentionTxCases(t, newDriver)
	if setDays != nil {
		retentionOrgCases(t, newStores, setDays)
	}
}

func retentionListCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("ListsDueBodiesOldestFirst", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores).ID
		txOld := bodyMessage(t, stores, org, model.StreamTransactional, 31, model.RecipientDelivered)
		txEdge := bodyMessage(t, stores, org, model.StreamTransactional, model.DefaultTxBodyPurgeDays, model.RecipientBounced)
		bodyMessage(t, stores, org, model.StreamTransactional, 29, model.RecipientDelivered) // inside retention
		bodyMessage(t, stores, org, model.StreamTransactional, 60, model.RecipientQueued)    // waiting
		bodyMessage(t, stores, org, model.StreamTransactional, 89, model.RecipientDeferred)  // waiting, below the ceiling
		ceiling := bodyMessage(t, stores, org, model.StreamTransactional, 90, model.RecipientQueued)
		bodyMessage(t, stores, org, model.StreamMarketing, 89, model.RecipientDelivered) // marketing keeps 90 days
		mkt := bodyMessage(t, stores, org, model.StreamMarketing, 91, model.RecipientSent)
		gone := bodyMessage(t, stores, org, model.StreamTransactional, 120, model.RecipientDelivered)
		require.NoError(t, stores.Retention.MarkBodyPurged(ctx, org, gone.ID, gone.BlobKey, base))
		noBody := newMessage(t, org)
		noBody.BlobKey, noBody.CreatedAt = "", daysAgo(100)
		require.NoError(t, stores.Messages.CreateMessage(ctx, org, noBody))

		cs, err := stores.Retention.ListPurgeableBodies(ctx, base, 100)
		require.NoError(t, err)
		require.Len(t, cs, 4)
		assert.Equal(t, model.PurgeCandidate{OrgID: org, MessageID: mkt.ID, Stream: model.StreamMarketing, BlobKey: mkt.BlobKey}, cs[0])
		assert.Equal(t, []model.MessageID{mkt.ID, ceiling.ID, txOld.ID, txEdge.ID}, purgeIDs(ctx, t, stores.Retention, base, 100))
		assert.Equal(t, model.StreamTransactional, cs[1].Stream)
		assert.Equal(t, ceiling.BlobKey, cs[1].BlobKey)
	})

	t.Run("LimitAndValidation", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		org := newOrg(t, s).ID
		older := bodyMessage(t, s, org, model.StreamTransactional, 40, model.RecipientDelivered)
		bodyMessage(t, s, org, model.StreamTransactional, 35, model.RecipientDelivered)
		assert.Equal(t, []model.MessageID{older.ID}, purgeIDs(ctx, t, s.Retention, base, 1))
		_, err := s.Retention.ListPurgeableBodies(ctx, base, 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = s.Retention.ListPurgeableBodies(ctx, time.Time{}, 10)
		require.ErrorIs(t, err, model.ErrInvalid)
		assert.Len(t, purgeIDs(ctx, t, s.Retention, base, ports.MaxPurgeBatch+1), 2, "an oversized limit is capped, not refused")
		assert.Empty(t, purgeIDs(ctx, t, s.Retention, daysAgo(20), 10), "nothing is due earlier")
	})

	t.Run("SettledRecipientsReleaseTheBody", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores).ID
		m := bodyMessage(t, stores, org, model.StreamTransactional, 45, model.RecipientQueued)
		assert.Empty(t, purgeIDs(ctx, t, stores.Retention, base, 10), "both recipients wait")
		ev := newEvent(t, m, model.EventDelivered, "ana@example.org", 0)
		ev.OccurredAt = daysAgo(44)
		require.NoError(t, stores.Messages.AppendEvents(ctx, org, []model.Event{ev}))
		assert.Empty(t, purgeIDs(ctx, t, stores.Retention, base, 10), "one recipient still waits")
		ev = newEvent(t, m, model.EventBounced, "bob@example.org", 0)
		ev.OccurredAt = daysAgo(44)
		require.NoError(t, stores.Messages.AppendEvents(ctx, org, []model.Event{ev}))
		assert.Equal(t, []model.MessageID{m.ID}, purgeIDs(ctx, t, stores.Retention, base, 10))
	})

	t.Run("SpansOrganizations", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		a := bodyMessage(t, s, newOrg(t, s).ID, model.StreamTransactional, 50, model.RecipientDelivered)
		b := bodyMessage(t, s, newOrg(t, s).ID, model.StreamTransactional, 40, model.RecipientDelivered)
		cs, err := s.Retention.ListPurgeableBodies(ctx, base, 10)
		require.NoError(t, err)
		require.Len(t, cs, 2)
		assert.Equal(t, a.OrgID, cs[0].OrgID)
		assert.Equal(t, b.OrgID, cs[1].OrgID)
	})
}

func retentionMarkCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("MarkIsIdempotent", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores).ID
		message := bodyMessage(t, stores, org, model.StreamTransactional, 31, model.RecipientDelivered)
		got, err := stores.Messages.GetMessage(ctx, org, message.ID)
		require.NoError(t, err)
		assert.True(t, got.BodyPurgedAt.IsZero(), "a new message keeps its body")

		require.NoError(t, stores.Retention.MarkBodyPurged(ctx, org, message.ID, "mime/other.eml", base))
		got, err = stores.Messages.GetMessage(ctx, org, message.ID)
		require.NoError(t, err)
		assert.Equal(t, message.BlobKey, got.BlobKey, "another key changes nothing")

		require.NoError(t, stores.Retention.MarkBodyPurged(ctx, org, message.ID, message.BlobKey, base))
		got, err = stores.Messages.GetMessage(ctx, org, message.ID)
		require.NoError(t, err)
		assert.Empty(t, got.BlobKey)
		sameTime(t, base, got.BodyPurgedAt)
		assert.Len(t, got.Recipients, 2, "metadata remains")
		assert.Equal(t, message.From, got.From)
		assert.Empty(t, purgeIDs(ctx, t, stores.Retention, base, 10), "a purged body is not listed again")

		require.NoError(t, stores.Retention.MarkBodyPurged(ctx, org, message.ID, message.BlobKey, base.Add(time.Hour)), "a repeat is harmless")
		got, err = stores.Messages.GetMessage(ctx, org, message.ID)
		require.NoError(t, err)
		sameTime(t, base, got.BodyPurgedAt, "a repeat keeps the first purge time")
	})

	t.Run("MarkErrors", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		org := newOrg(t, s).ID
		other := newOrg(t, s).ID
		m := bodyMessage(t, s, org, model.StreamTransactional, 31, model.RecipientDelivered)
		require.ErrorIs(t, s.Retention.MarkBodyPurged(ctx, org, model.NewMessageID(newUUID(t)), m.BlobKey, base), model.ErrNotFound)
		require.ErrorIs(t, s.Retention.MarkBodyPurged(ctx, other, m.ID, m.BlobKey, base), model.ErrNotFound,
			"another organization cannot purge the message")
		require.ErrorIs(t, s.Retention.MarkBodyPurged(ctx, org, m.ID, "", base), model.ErrInvalid)
		require.ErrorIs(t, s.Retention.MarkBodyPurged(ctx, org, m.ID, m.BlobKey, time.Time{}), model.ErrInvalid)
		got, err := s.Messages.GetMessage(ctx, org, m.ID)
		require.NoError(t, err)
		assert.Equal(t, m.BlobKey, got.BlobKey)
	})

	t.Run("CreateIgnoresBodyPurgedAt", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		org := newOrg(t, s).ID
		m := newMessage(t, org)
		m.BodyPurgedAt = base
		require.NoError(t, s.Messages.CreateMessage(ctx, org, m))
		got, err := s.Messages.GetMessage(ctx, org, m.ID)
		require.NoError(t, err)
		assert.True(t, got.BodyPurgedAt.IsZero())
	})
}

func retentionTxCases(t *testing.T, newDriver TxFactory) {
	t.Helper()
	t.Run("TenantTransactionSeesOneOrganization", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s, tx := newDriver(t)
		orgA, orgB := newOrg(t, s).ID, newOrg(t, s).ID
		a := bodyMessage(t, s, orgA, model.StreamTransactional, 50, model.RecipientDelivered)
		b := bodyMessage(t, s, orgB, model.StreamTransactional, 60, model.RecipientDelivered)
		require.NoError(t, tx.InTenantTx(ctx, orgA, func(ctx context.Context, st ports.Stores) error {
			assert.Equal(t, []model.MessageID{a.ID}, purgeIDs(ctx, t, st.Retention, base, 10))
			require.ErrorIs(t, st.Retention.MarkBodyPurged(ctx, orgB, b.ID, b.BlobKey, base), model.ErrNotFound)
			return st.Retention.MarkBodyPurged(ctx, orgA, a.ID, a.BlobKey, base)
		}))
		assert.Equal(t, []model.MessageID{b.ID}, purgeIDs(ctx, t, s.Retention, base, 10))
	})
}

func retentionOrgCases(t *testing.T, newStores Factory, setDays TxBodyPurgeDaysSetter) {
	t.Helper()
	t.Run("PerOrganizationRetention", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		now, short, long := newOrg(t, stores).ID, newOrg(t, stores).ID, newOrg(t, stores).ID
		setDays(t, stores, now, 0)
		setDays(t, stores, short, 7)
		setDays(t, stores, long, model.MaxBodyRetentionDays)
		immediate := bodyMessage(t, stores, now, model.StreamTransactional, 0, model.RecipientDelivered)
		bodyMessage(t, stores, now, model.StreamTransactional, 0, model.RecipientQueued) // still waiting
		bodyMessage(t, stores, now, model.StreamMarketing, 10, model.RecipientDelivered) // marketing keeps 90 days
		week := bodyMessage(t, stores, short, model.StreamTransactional, 8, model.RecipientDelivered)
		bodyMessage(t, stores, short, model.StreamTransactional, 6, model.RecipientDelivered)
		bodyMessage(t, stores, long, model.StreamTransactional, 89, model.RecipientDelivered)
		ceiling := bodyMessage(t, stores, long, model.StreamTransactional, 90, model.RecipientQueued)
		assert.Equal(t, []model.MessageID{ceiling.ID, week.ID, immediate.ID}, purgeIDs(ctx, t, stores.Retention, base, 10))
	})
}
