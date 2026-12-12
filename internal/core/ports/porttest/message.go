package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func newMessage(t *testing.T, orgID model.OrgID) model.Message {
	t.Helper()
	return model.Message{
		ID:             model.NewMessageID(newUUID(t)),
		OrgID:          orgID,
		DomainID:       model.NewDomainID(newUUID(t)),
		CredentialID:   model.NewCredentialID(newUUID(t)),
		Stream:         model.StreamTransactional,
		Source:         model.SourceREST,
		IdempotencyKey: unique("idem-"),
		From:           "billing@acme.example",
		SubjectSHA256:  []byte{1, 2, 3},
		Recipients: []model.Recipient{
			{Email: "ana@example.org", Type: model.RecipientTo, Status: model.RecipientQueued},
			{Email: "bob@example.org", Type: model.RecipientCc, Status: model.RecipientQueued},
		},
		Tags:      []string{"receipt"},
		SizeBytes: 2048,
		BlobKey:   "mime/raw-0001.eml",
		CreatedAt: base,
	}
}

func newEvent(t *testing.T, m model.Message, typ model.EventType, rcpt string, n int) model.Event {
	t.Helper()
	return model.Event{
		ID:         model.NewEventID(newUUID(t)),
		OrgID:      m.OrgID,
		MessageID:  m.ID,
		Type:       typ,
		Recipient:  rcpt,
		SMTPCode:   250,
		Detail:     "2.0.0 OK",
		OccurredAt: at(n),
	}
}

func recipient(t *testing.T, m model.Message, email string) model.Recipient {
	t.Helper()
	for _, r := range m.Recipients {
		if r.Email == email {
			return r
		}
	}
	require.FailNow(t, "recipient not found", email)
	return model.Recipient{}
}

// RunMessageStoreSuite checks ports.MessageStore.
func RunMessageStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("create and get", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		message := newMessage(t, org.ID)
		require.NoError(t, s.Messages.CreateMessage(t.Context(), message.OrgID, message))
		got, err := s.Messages.GetMessage(t.Context(), org.ID, message.ID)
		require.NoError(t, err)
		assert.Equal(t, message.ID, got.ID)
		assert.Equal(t, message.OrgID, got.OrgID)
		assert.Equal(t, message.DomainID, got.DomainID)
		assert.Equal(t, message.CredentialID, got.CredentialID)
		assert.Equal(t, message.Stream, got.Stream)
		assert.Equal(t, message.Source, got.Source)
		assert.Equal(t, message.IdempotencyKey, got.IdempotencyKey)
		assert.Equal(t, message.From, got.From)
		assert.Equal(t, message.SubjectSHA256, got.SubjectSHA256)
		assert.Equal(t, message.Tags, got.Tags)
		assert.Equal(t, message.SizeBytes, got.SizeBytes)
		assert.Equal(t, message.BlobKey, got.BlobKey)
		sameTime(t, message.CreatedAt, got.CreatedAt)
		require.Len(t, got.Recipients, 2)
		assert.ElementsMatch(t, message.Recipients, got.Recipients)
	})

	t.Run("tracking override round trips", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		for _, want := range []*bool{nil, new(true), new(false)} {
			message := newMessage(t, org.ID)
			message.Tracking = want
			require.NoError(t, s.Messages.CreateMessage(t.Context(), message.OrgID, message))
			got, err := s.Messages.GetMessage(t.Context(), org.ID, message.ID)
			require.NoError(t, err)
			assert.Equal(t, want, got.Tracking)
		}
	})

	t.Run("not found, conflict and invalid", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		m := newMessage(t, org.ID)
		require.NoError(t, stores.Messages.CreateMessage(ctx, m.OrgID, m))
		require.ErrorIs(t, stores.Messages.CreateMessage(ctx, m.OrgID, m), model.ErrConflict)
		ghostOrg := missingOrg(t)
		require.ErrorIs(t, stores.Messages.CreateMessage(ctx, ghostOrg, newMessage(t, ghostOrg)), model.ErrNotFound)
		for _, mutate := range []func(*model.Message){
			func(m *model.Message) { m.ID = "" },
			func(m *model.Message) { m.CreatedAt = time.Time{} },
			func(m *model.Message) { m.Stream = model.StreamAll },
			func(m *model.Message) { m.Stream = "sms" },
		} {
			bad := newMessage(t, org.ID)
			mutate(&bad)
			require.ErrorIs(t, stores.Messages.CreateMessage(ctx, org.ID, bad), model.ErrInvalid)
		}
		other := newOrg(t, stores)
		var last model.Message
		checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
			last = newMessage(t, org.ID)
			return stores.Messages.CreateMessage(ctx, tenant, last)
		})
		_, err := stores.Messages.GetMessage(ctx, org.ID, last.ID)
		require.NoError(t, err)

		missing := model.NewMessageID(newUUID(t))
		_, err = stores.Messages.GetMessage(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Messages.ListMessageEvents(ctx, org.ID, missing, model.PageRequest{})
		require.ErrorIs(t, err, model.ErrNotFound)
		ghost := newMessage(t, org.ID)
		require.ErrorIs(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{newEvent(t, ghost, model.EventSent, "ana@example.org", 1)}), model.ErrNotFound)
	})

	t.Run("events update recipients", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		message := newMessage(t, org.ID)
		require.NoError(t, stores.Messages.CreateMessage(ctx, message.OrgID, message))

		delivered := newEvent(t, message, model.EventDelivered, "ana@example.org", 10)
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{
			newEvent(t, message, model.EventSent, "ana@example.org", 5),
			delivered,
			newEvent(t, message, model.EventOpened, "ana@example.org", 20),
		}))
		bounce := newEvent(t, message, model.EventBounced, "bob@example.org", 7)
		bounce.SMTPCode = 550
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{bounce}))
		// A late, older event must not roll the state back.
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{newEvent(t, message, model.EventDeferred, "ana@example.org", 8)}))
		// Redelivery of the same event is skipped.
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{delivered}))

		got, err := stores.Messages.GetMessage(ctx, org.ID, message.ID)
		require.NoError(t, err)
		ana := recipient(t, got, "ana@example.org")
		assert.Equal(t, model.RecipientDelivered, ana.Status)
		assert.Equal(t, 250, ana.LastSMTPCode)
		sameTime(t, at(10), ana.LastEventAt)
		bob := recipient(t, got, "bob@example.org")
		assert.Equal(t, model.RecipientBounced, bob.Status)
		assert.Equal(t, 550, bob.LastSMTPCode)

		events := collect(t, 2, func(p model.PageRequest) (model.Page[model.Event], error) {
			return stores.Messages.ListMessageEvents(ctx, org.ID, message.ID, p)
		})
		require.Len(t, events, 5, "duplicate event stored once")
		for i := 1; i < len(events); i++ {
			assert.False(t, events[i].OccurredAt.Before(events[i-1].OccurredAt), "oldest first")
		}
		assert.Equal(t, model.EventSent, events[0].Type)
		assert.Equal(t, model.EventOpened, events[4].Type)
		assert.Equal(t, delivered.Detail, events[3].Detail)
		_, err = stores.Messages.ListMessageEvents(ctx, org.ID, message.ID, model.PageRequest{Cursor: "%%bad%%"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("recipients never move back to an earlier stage", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		message := newMessage(t, org.ID)
		require.NoError(t, stores.Messages.CreateMessage(ctx, message.OrgID, message))
		// The MTA reports ana delivered before the dispatcher records its
		// (later stamped) "sent"; bob is sent, then the MTA defers him.
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{
			newEvent(t, message, model.EventDelivered, "ana@example.org", 1),
			newEvent(t, message, model.EventSent, "bob@example.org", 1),
		}))
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{
			newEvent(t, message, model.EventSent, "ana@example.org", 2),
			newEvent(t, message, model.EventDeferred, "bob@example.org", 3),
		}))
		got, err := stores.Messages.GetMessage(ctx, org.ID, message.ID)
		require.NoError(t, err)
		ana := recipient(t, got, "ana@example.org")
		assert.Equal(t, model.RecipientDelivered, ana.Status, "a later sent does not undo a delivery")
		sameTime(t, at(1), ana.LastEventAt)
		assert.Equal(t, model.RecipientSent, recipient(t, got, "bob@example.org").Status,
			"an MTA deferral keeps the recipient with the MTA")
		// A settled state still follows a later settled one.
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{
			newEvent(t, message, model.EventComplained, "ana@example.org", 4),
			newEvent(t, message, model.EventBounced, "bob@example.org", 4),
		}))
		got, err = stores.Messages.GetMessage(ctx, org.ID, message.ID)
		require.NoError(t, err)
		assert.Equal(t, model.RecipientComplained, recipient(t, got, "ana@example.org").Status)
		assert.Equal(t, model.RecipientBounced, recipient(t, got, "bob@example.org").Status)
		events := collect(t, 10, func(p model.PageRequest) (model.Page[model.Event], error) {
			return stores.Messages.ListMessageEvents(ctx, org.ID, message.ID, p)
		})
		assert.Len(t, events, 6, "every event stays in the timeline")
	})

	t.Run("append is atomic", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		message := newMessage(t, org.ID)
		require.NoError(t, stores.Messages.CreateMessage(ctx, message.OrgID, message))
		ghost := newMessage(t, org.ID)
		err := stores.Messages.AppendEvents(ctx, org.ID, []model.Event{
			newEvent(t, message, model.EventSent, "ana@example.org", 1),
			newEvent(t, ghost, model.EventSent, "ana@example.org", 1),
		})
		require.ErrorIs(t, err, model.ErrNotFound)
		page, err := stores.Messages.ListMessageEvents(ctx, org.ID, message.ID, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items, "nothing stored when one event fails")

		noID := newEvent(t, message, model.EventSent, "ana@example.org", 1)
		noID.ID = ""
		require.ErrorIs(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{noID}), model.ErrInvalid)
		noTime := newEvent(t, message, model.EventSent, "ana@example.org", 1)
		noTime.OccurredAt = time.Time{}
		require.ErrorIs(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{noTime}), model.ErrInvalid)
		require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, nil))
	})

	t.Run("tenant isolation", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		message := newMessage(t, orgA.ID)
		require.NoError(t, stores.Messages.CreateMessage(ctx, message.OrgID, message))

		_, err := stores.Messages.GetMessage(ctx, orgB.ID, message.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Messages.ListMessageEvents(ctx, orgB.ID, message.ID, model.PageRequest{})
		require.ErrorIs(t, err, model.ErrNotFound)

		forged := newEvent(t, message, model.EventComplained, "ana@example.org", 3)
		require.ErrorIs(t, stores.Messages.AppendEvents(ctx, orgB.ID, []model.Event{forged}), model.ErrInvalid,
			"event org must match the caller's org")
		forged.OrgID = orgB.ID
		require.ErrorIs(t, stores.Messages.AppendEvents(ctx, orgB.ID, []model.Event{forged}), model.ErrNotFound,
			"org B cannot append to org A's message")

		got, err := stores.Messages.GetMessage(ctx, orgA.ID, message.ID)
		require.NoError(t, err)
		assert.Equal(t, model.RecipientQueued, recipient(t, got, "ana@example.org").Status)
	})
}
