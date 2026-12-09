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

// storedMessage creates a message in orgID and returns it.
func storedMessage(ctx context.Context, t *testing.T, s ports.Stores, orgID model.OrgID) model.Message {
	t.Helper()
	m := newMessage(t, orgID)
	require.NoError(t, s.Messages.CreateMessage(ctx, orgID, m))
	return m
}

func newOutboxEntry(m model.Message, n int) model.OutboxEntry {
	return model.OutboxEntry{OrgID: m.OrgID, MessageID: m.ID, Stream: m.Stream, CreatedAt: at(n)}
}

// RunOutboxStoreSuite checks ports.OutboxStore.
func RunOutboxStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	const lease = time.Minute

	t.Run("enqueue, claim, lease and ack", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		messageA, messageB := storedMessage(ctx, t, stores, orgA.ID), storedMessage(ctx, t, stores, orgB.ID)
		require.NoError(t, stores.Outbox.Enqueue(ctx, orgB.ID, newOutboxEntry(messageB, 2)))
		require.NoError(t, stores.Outbox.Enqueue(ctx, orgA.ID, newOutboxEntry(messageA, 1)))

		claimed, err := stores.Outbox.Claim(ctx, at(10), lease, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 2, "the relay spans every organization")
		assert.Equal(t, messageA.ID, claimed[0].MessageID, "oldest first")
		assert.Equal(t, orgA.ID, claimed[0].OrgID)
		assert.Equal(t, messageA.Stream, claimed[0].Stream)
		sameTime(t, at(1), claimed[0].CreatedAt)
		assert.Equal(t, 1, claimed[0].Attempts)
		sameTime(t, at(10).Add(lease), claimed[0].LeaseUntil)
		assert.Equal(t, messageB.ID, claimed[1].MessageID)

		claimed, err = stores.Outbox.Claim(ctx, at(10).Add(lease-time.Second), lease, 10)
		require.NoError(t, err)
		assert.Empty(t, claimed, "leased entries are not claimed again")

		claimed, err = stores.Outbox.Claim(ctx, at(10).Add(lease), lease, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 2, "claimable again once the lease ended")
		assert.Equal(t, 2, claimed[0].Attempts)

		require.ErrorIs(t, stores.Outbox.Ack(ctx, orgB.ID, messageA.ID), model.ErrNotFound, "org B cannot ack org A's entry")
		require.NoError(t, stores.Outbox.Ack(ctx, orgA.ID, messageA.ID))
		require.ErrorIs(t, stores.Outbox.Ack(ctx, orgA.ID, messageA.ID), model.ErrNotFound)
		claimed, err = stores.Outbox.Claim(ctx, at(1000), lease, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		assert.Equal(t, messageB.ID, claimed[0].MessageID, "acked entries are gone")
	})

	t.Run("claim respects the limit and order", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		ids := make([]model.MessageID, 5)
		for i := range ids {
			m := storedMessage(ctx, t, stores, org.ID)
			ids[i] = m.ID
			require.NoError(t, stores.Outbox.Enqueue(ctx, org.ID, newOutboxEntry(m, 10-i)))
		}
		claimed, err := stores.Outbox.Claim(ctx, at(100), lease, 2)
		require.NoError(t, err)
		require.Len(t, claimed, 2)
		assert.Equal(t, ids[4], claimed[0].MessageID)
		assert.Equal(t, ids[3], claimed[1].MessageID)
		claimed, err = stores.Outbox.Claim(ctx, at(100), lease, 10)
		require.NoError(t, err)
		assert.Len(t, claimed, 3)
	})

	t.Run("errors", func(t *testing.T) {
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		m := storedMessage(ctx, t, stores, org.ID)
		require.NoError(t, stores.Outbox.Enqueue(ctx, org.ID, newOutboxEntry(m, 0)))
		require.ErrorIs(t, stores.Outbox.Enqueue(ctx, org.ID, newOutboxEntry(m, 1)), model.ErrConflict, "one entry per message")

		ghost := newMessage(t, org.ID)
		require.ErrorIs(t, stores.Outbox.Enqueue(ctx, org.ID, newOutboxEntry(ghost, 0)), model.ErrNotFound, "the message must exist")
		foreign := storedMessage(ctx, t, stores, other.ID)
		forged := newOutboxEntry(foreign, 0)
		forged.OrgID = org.ID
		require.ErrorIs(t, stores.Outbox.Enqueue(ctx, org.ID, forged), model.ErrNotFound, "the message must exist in the tenant")

		for _, mutate := range []func(*model.OutboxEntry){
			func(e *model.OutboxEntry) { e.MessageID = "" },
			func(e *model.OutboxEntry) { e.Stream = model.StreamAll },
			func(e *model.OutboxEntry) { e.CreatedAt = time.Time{} },
		} {
			bad := newOutboxEntry(storedMessage(ctx, t, stores, org.ID), 0)
			mutate(&bad)
			require.ErrorIs(t, stores.Outbox.Enqueue(ctx, org.ID, bad), model.ErrInvalid)
		}
		checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
			return stores.Outbox.Enqueue(ctx, tenant, newOutboxEntry(storedMessage(ctx, t, stores, org.ID), 0))
		})

		_, err := stores.Outbox.Claim(ctx, at(0), 0, 1)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = stores.Outbox.Claim(ctx, at(0), lease, 0)
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("concurrent claims never share an entry", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		const entries = 8
		for i := range entries {
			require.NoError(t, stores.Outbox.Enqueue(ctx, org.ID, newOutboxEntry(storedMessage(ctx, t, stores, org.ID), i)))
		}
		type result struct {
			claimed []model.OutboxEntry
			err     error
		}
		results := race(raceCount, func(int) result {
			claimed, err := stores.Outbox.Claim(ctx, at(100), lease, 1)
			return result{claimed, err}
		})
		seen := map[model.MessageID]int{}
		for _, r := range results {
			require.NoError(t, r.err)
			for _, e := range r.claimed {
				seen[e.MessageID]++
			}
		}
		assert.Len(t, seen, entries, "every entry is claimed")
		for id, n := range seen {
			assert.Equal(t, 1, n, "entry %s claimed once", id)
		}
	})
}
