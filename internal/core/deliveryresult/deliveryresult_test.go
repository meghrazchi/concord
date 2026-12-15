package deliveryresult_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/deliveryresult"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/verp"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const (
	orgA  model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	orgB  model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	domA  model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	domB  model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	msgA  model.MessageID    = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	msgB  model.MessageID    = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	ghost model.MessageID    = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2G"
	cred  model.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
)

var baseTime = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

type fixture struct {
	store *memory.Store
	codec *verp.Codec
	clock *clock.Manual
	svc   *deliveryresult.Service
	logs  *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := t.Context()
	codec, err := verp.New(bytes.Repeat([]byte("k"), 32))
	require.NoError(t, err)
	fixture := &fixture{store: memory.New(), codec: codec, clock: clock.NewManual(baseTime), logs: &bytes.Buffer{}}
	for _, seed := range []struct {
		org model.OrgID
		dom model.DomainID
		msg model.MessageID
		rc  []string
		st  model.Stream
	}{
		{orgA, domA, msgA, []string{"ana@example.org", "bo@example.org"}, model.StreamMarketing},
		{orgB, domB, msgB, []string{"cy@example.org"}, model.StreamTransactional},
	} {
		require.NoError(t, fixture.store.CreateOrganization(ctx, model.Organization{ID: seed.org, Slug: string(seed.org)[20:], CreatedAt: baseTime}))
		require.NoError(t, fixture.store.CreateDomain(ctx, seed.org, model.Domain{ID: seed.dom, OrgID: seed.org, Name: string(seed.dom)[20:] + ".test", Status: model.DomainActive, CreatedAt: baseTime}))
		m := model.Message{ID: seed.msg, OrgID: seed.org, DomainID: seed.dom, CredentialID: cred, Stream: seed.st, Source: model.SourceREST, From: "a@x.test", CreatedAt: baseTime}
		for _, r := range seed.rc {
			m.Recipients = append(m.Recipients, model.Recipient{Email: r, Type: model.RecipientTo, Status: model.RecipientSent, LastEventAt: baseTime})
		}
		require.NoError(t, fixture.store.CreateMessage(ctx, seed.org, m))
	}
	svc, err := deliveryresult.New(deliveryresult.Deps{
		Tx: fixture.store, Suppressions: fixture.store, Codec: codec, Clock: fixture.clock,
		Logger: slog.New(slog.NewTextHandler(fixture.logs, nil)),
	})
	require.NoError(t, err)
	fixture.svc = svc
	return fixture
}

func (f *fixture) rp(t *testing.T, org model.OrgID, msg model.MessageID, idx int) string {
	t.Helper()
	a, err := f.codec.Address(verp.Token{OrgID: org, MessageID: msg, Recipient: idx}, "bounce.x.test")
	require.NoError(t, err)
	return a
}

func (f *fixture) events(t *testing.T, org model.OrgID, msg model.MessageID) []model.Event {
	t.Helper()
	p, err := f.store.ListMessageEvents(t.Context(), org, msg, model.PageRequest{Size: 100})
	require.NoError(t, err)
	return p.Items
}

func (f *fixture) status(t *testing.T, org model.OrgID, msg model.MessageID, idx int) model.RecipientStatus {
	t.Helper()
	m, err := f.store.GetMessage(t.Context(), org, msg)
	require.NoError(t, err)
	return m.Recipients[idx].Status
}

func TestRecordMapsKindsToEvents(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	at := baseTime.Add(time.Minute)
	sum, err := fixture.svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "k1", Kind: deliveryresult.KindTransientFailure, ReturnPath: fixture.rp(t, orgA, msgA, 0), Recipient: "ANA@example.org", SMTPCode: 451, Diagnostic: "4.2.1 try later", OccurredAt: at},
		{EventKey: "k2", Kind: deliveryresult.KindDelivered, ReturnPath: fixture.rp(t, orgA, msgA, 0), SMTPCode: 250, Diagnostic: "ok", OccurredAt: at.Add(time.Second)},
		{EventKey: "k3", Kind: deliveryresult.KindExpiration, ReturnPath: fixture.rp(t, orgA, msgA, 1), Diagnostic: "5.4.7 expired", OccurredAt: at},
	})
	require.NoError(t, err)
	assert.Equal(t, deliveryresult.Summary{Recorded: 3}, sum)
	evs := fixture.events(t, orgA, msgA)
	require.Len(t, evs, 3)
	byType := map[model.EventType]model.Event{}
	for _, e := range evs {
		byType[e.Type] = e
		assert.Equal(t, orgA, e.OrgID)
		assert.Equal(t, "evt_", string(e.ID)[:4])
	}
	assert.Equal(t, "ana@example.org", byType[model.EventDeferred].Recipient, "the recipient comes from the message, not the report")
	assert.Equal(t, "soft 4.2.1 4.2.1 try later", byType[model.EventDeferred].Detail)
	assert.Equal(t, 250, byType[model.EventDelivered].SMTPCode)
	assert.Equal(t, "bo@example.org", byType[model.EventBounced].Recipient)
	assert.Contains(t, byType[model.EventBounced].Detail, "expired")
	assert.Equal(t, model.RecipientDelivered, fixture.status(t, orgA, msgA, 0))
	assert.Equal(t, model.RecipientBounced, fixture.status(t, orgA, msgA, 1))
	_, err = fixture.store.FindSuppression(t.Context(), orgA, "bo@example.org", model.StreamAll)
	require.ErrorIs(t, err, model.ErrNotFound, "an expiration never suppresses")
}

func TestRecordHardBounceSuppressesTenantAndPlatform(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	res := []deliveryresult.Result{{
		EventKey: "hb", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 1),
		Recipient: "bo@example.org", SMTPCode: 550, Enhanced: "5.1.1", Diagnostic: "user unknown",
	}}
	sum, err := fixture.svc.Record(t.Context(), res)
	require.NoError(t, err)
	assert.Equal(t, 1, sum.Recorded)
	evs := fixture.events(t, orgA, msgA)
	require.Len(t, evs, 1)
	assert.Equal(t, model.EventBounced, evs[0].Type)
	assert.Equal(t, baseTime, evs[0].OccurredAt, "a zero time is the clock's now")
	assert.Equal(t, "hard 5.1.1 user unknown", evs[0].Detail)

	tenant, err := fixture.store.FindSuppression(t.Context(), orgA, "bo@example.org", model.StreamTransactional)
	require.NoError(t, err)
	assert.Equal(t, orgA, tenant.OrgID)
	assert.Equal(t, model.SuppressHardBounce, tenant.Reason)
	assert.Equal(t, model.StreamAll, tenant.Stream)
	global, err := fixture.store.FindSuppression(t.Context(), orgB, "bo@example.org", model.StreamTransactional)
	require.NoError(t, err, "an invalid mailbox is suppressed for every tenant")
	assert.Empty(t, global.OrgID)

	// Redelivery is harmless: no new event, no error.
	sum, err = fixture.svc.Record(t.Context(), res)
	require.NoError(t, err)
	assert.Equal(t, 1, sum.Recorded)
	assert.Len(t, fixture.events(t, orgA, msgA), 1)
}

func TestRecordNonAddressFailuresDoNotSuppress(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	sum, err := fixture.svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "b1", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 0), SMTPCode: 554, Enhanced: "5.7.1", Diagnostic: "blocked using spamhaus"},
		{EventKey: "b2", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 1), SMTPCode: 550, Enhanced: "5.2.1", Diagnostic: "mailbox disabled"},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, sum.Recorded)
	_, err = fixture.store.FindSuppression(t.Context(), orgA, "ana@example.org", model.StreamAll)
	require.ErrorIs(t, err, model.ErrNotFound, "a reputation block is not the recipient's fault")
	s, err := fixture.store.FindSuppression(t.Context(), orgA, "bo@example.org", model.StreamAll)
	require.NoError(t, err, "a disabled mailbox is suppressed for the tenant")
	assert.Equal(t, orgA, s.OrgID)
	_, err = fixture.store.FindSuppression(t.Context(), orgB, "bo@example.org", model.StreamAll)
	require.ErrorIs(t, err, model.ErrNotFound, "but not platform-wide")
}

func TestRecordComplaint(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	sum, err := fixture.svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "c1", Kind: deliveryresult.KindFeedback, ReturnPath: fixture.rp(t, orgA, msgA, 0), FeedbackType: "Abuse"},
		{EventKey: "c2", Kind: deliveryresult.KindFeedback, ReturnPath: fixture.rp(t, orgA, msgA, 1), FeedbackType: "not-spam"},
	})
	require.NoError(t, err)
	assert.Equal(t, deliveryresult.Summary{Recorded: 1, Ignored: 1}, sum)
	evs := fixture.events(t, orgA, msgA)
	require.Len(t, evs, 1)
	assert.Equal(t, model.EventComplained, evs[0].Type)
	assert.Equal(t, "complaint abuse", evs[0].Detail)
	s, err := fixture.store.FindSuppression(t.Context(), orgA, "ana@example.org", model.StreamMarketing)
	require.NoError(t, err)
	assert.Equal(t, model.SuppressComplaint, s.Reason)
	assert.Equal(t, model.StreamMarketing, s.Stream, "a complaint suppresses the message's stream")
	_, err = fixture.store.FindSuppression(t.Context(), orgA, "ana@example.org", model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestRecordRejectsUnattributable(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	other, err := verp.New(bytes.Repeat([]byte("z"), 32))
	require.NoError(t, err)
	forged, err := other.Address(verp.Token{OrgID: orgA, MessageID: msgA, Recipient: 0}, "bounce.x.test")
	require.NoError(t, err)
	good := fixture.rp(t, orgA, msgA, 0)
	sum, err := fixture.svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "r1", Kind: deliveryresult.KindBounce, ReturnPath: forged, SMTPCode: 550, Enhanced: "5.1.1"},
		{EventKey: "r2", Kind: deliveryresult.KindBounce, ReturnPath: good, Recipient: "someone-else@example.org", SMTPCode: 550, Enhanced: "5.1.1"},
		{EventKey: "r3", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, ghost, 0), SMTPCode: 550},
		{EventKey: "r4", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 9), SMTPCode: 550},
		{EventKey: "r5", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgB, msgA, 0), SMTPCode: 550},
		{EventKey: "", Kind: deliveryresult.KindBounce, ReturnPath: good, SMTPCode: 550},
		{EventKey: string(bytes.Repeat([]byte("k"), 201)), Kind: deliveryresult.KindDelivered, ReturnPath: good},
		{EventKey: "i1", Kind: deliveryresult.KindDelivered, ReturnPath: "noreply@x.test"},
		{EventKey: "i2", Kind: "reception", ReturnPath: good},
		{EventKey: "r6", Kind: deliveryresult.KindDelivered, ReturnPath: good[:20] + "@x.test"},
	})
	require.NoError(t, err)
	assert.Equal(t, deliveryresult.Summary{Rejected: 7, Ignored: 3}, sum)
	assert.Empty(t, fixture.events(t, orgA, msgA))
	assert.Empty(t, fixture.events(t, orgB, msgB), "a token naming another tenant's message changes nothing there")
	_, err = fixture.store.FindSuppression(t.Context(), orgA, "someone-else@example.org", model.StreamAll)
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.NotContains(t, fixture.logs.String(), "example.org", "logs carry no addresses")
}

func TestRecordSeveralOrganizations(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sum, err := f.svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "a", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgA, msgA, 0)},
		{EventKey: "b", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgB, msgB, 0)},
		{EventKey: "a", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgA, msgA, 0)},
	})
	require.NoError(t, err)
	assert.Equal(t, 3, sum.Recorded, "an in-batch duplicate counts as recorded")
	assert.Len(t, f.events(t, orgA, msgA), 1)
	assert.Len(t, f.events(t, orgB, msgB), 1)
	assert.Equal(t, model.RecipientDelivered, f.status(t, orgB, msgB, 0))
}

func TestRecordBatchLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err := f.svc.Record(t.Context(), make([]deliveryresult.Result, deliveryresult.MaxBatch+1))
	require.ErrorIs(t, err, model.ErrInvalid)
}

// failingTx wraps a transactor and fails one store call.
type failingTx struct {
	inner  ports.Transactor
	failOn string
}

type failingMessages struct {
	ports.MessageStore
	failOn string
}

func (m failingMessages) GetMessage(ctx context.Context, org model.OrgID, id model.MessageID) (model.Message, error) {
	if m.failOn == "get" {
		return model.Message{}, model.ErrUnavailable
	}
	return m.MessageStore.GetMessage(ctx, org, id)
}

func (m failingMessages) ListMessageEvents(ctx context.Context, org model.OrgID, id model.MessageID, p model.PageRequest) (model.Page[model.Event], error) {
	if m.failOn == "list" {
		return model.Page[model.Event]{}, model.ErrUnavailable
	}
	return m.MessageStore.ListMessageEvents(ctx, org, id, p)
}

func (m failingMessages) AppendEvents(ctx context.Context, org model.OrgID, evs []model.Event) error {
	if m.failOn == "append" {
		return model.ErrUnavailable
	}
	return m.MessageStore.AppendEvents(ctx, org, evs)
}

type failingSups struct {
	ports.SuppressionStore
	failOn string
}

func (s failingSups) AddSuppression(ctx context.Context, org model.OrgID, sup model.Suppression) error {
	if s.failOn == "add" {
		return model.ErrUnavailable
	}
	return s.SuppressionStore.AddSuppression(ctx, org, sup)
}

func (s failingSups) AddGlobalSuppression(ctx context.Context, sup model.Suppression) error {
	if s.failOn == "global" {
		return model.ErrUnavailable
	}
	return s.SuppressionStore.AddGlobalSuppression(ctx, sup)
}

func (t failingTx) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	return t.inner.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		tx.Messages = failingMessages{MessageStore: tx.Messages, failOn: t.failOn}
		tx.Suppressions = failingSups{SuppressionStore: tx.Suppressions, failOn: t.failOn}
		return fn(ctx, tx)
	})
}

func TestRecordStoreFailures(t *testing.T) {
	t.Parallel()
	for _, failOn := range []string{"get", "list", "append", "add", "global"} {
		t.Run(failOn, func(t *testing.T) {
			t.Parallel()
			fixture := newFixture(t)
			svc, err := deliveryresult.New(deliveryresult.Deps{
				Tx: failingTx{inner: fixture.store, failOn: failOn}, Suppressions: failingSups{SuppressionStore: fixture.store, failOn: failOn},
				Codec: fixture.codec, Clock: fixture.clock, Logger: slog.New(slog.DiscardHandler),
			})
			require.NoError(t, err)
			_, err = svc.Record(t.Context(), []deliveryresult.Result{{
				EventKey: "x", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 0), SMTPCode: 550, Enhanced: "5.1.1",
			}})
			require.ErrorIs(t, err, model.ErrUnavailable)
			if failOn != "global" {
				assert.Empty(t, fixture.events(t, orgA, msgA), "nothing is stored when the transaction fails")
			}
		})
	}
}

func TestNewRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := deliveryresult.New(deliveryresult.Deps{})
	require.Error(t, err)
	require.NotErrorIs(t, err, model.ErrInvalid)
}

// TestRecordReplayRestoresLostGlobalSuppression guards the window between
// the tenant commit and the platform-wide write: a replay of the batch, now
// a duplicate in the timeline, must still write the global entry.
func TestRecordReplayRestoresLostGlobalSuppression(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	res := []deliveryresult.Result{{
		EventKey: "hb-lost", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 1),
		Recipient: "bo@example.org", SMTPCode: 550, Enhanced: "5.1.1", Diagnostic: "user unknown",
	}}
	broken, err := deliveryresult.New(deliveryresult.Deps{
		Tx: fixture.store, Suppressions: failingSups{SuppressionStore: fixture.store, failOn: "global"},
		Codec: fixture.codec, Clock: fixture.clock, Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	_, err = broken.Record(t.Context(), res)
	require.ErrorIs(t, err, model.ErrUnavailable, "the MTA must redeliver")
	require.Len(t, fixture.events(t, orgA, msgA), 1, "the tenant transaction committed")
	_, err = fixture.store.FindSuppression(t.Context(), orgB, "bo@example.org", model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrNotFound)

	sum, err := fixture.svc.Record(t.Context(), res)
	require.NoError(t, err)
	assert.Equal(t, deliveryresult.Summary{Recorded: 1}, sum)
	assert.Len(t, fixture.events(t, orgA, msgA), 1, "the replay adds no event")
	global, err := fixture.store.FindSuppression(t.Context(), orgB, "bo@example.org", model.StreamTransactional)
	require.NoError(t, err, "the replay writes the platform-wide suppression")
	assert.Empty(t, global.OrgID)
	assert.Equal(t, model.SuppressHardBounce, global.Reason)
}

func TestRecordMovesTheContactBook(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	contacts := map[string]model.ContactID{}
	for i, email := range []string{"ana@example.org", "bo@example.org"} {
		id := model.NewContactID(model.UUID{byte(i + 1)})
		_, err := fixture.store.UpsertContacts(ctx, orgA, []model.ContactUpsert{{
			ID: id, Email: email, Status: model.ContactSubscribed, At: baseTime,
			Consent: model.Consent{Source: "signup_form", At: baseTime},
		}})
		require.NoError(t, err)
		contacts[email] = id
	}
	_, err := fixture.svc.Record(ctx, []deliveryresult.Result{
		{EventKey: "c1", Kind: deliveryresult.KindFeedback, ReturnPath: fixture.rp(t, orgA, msgA, 0), FeedbackType: "Abuse"},
		{EventKey: "hb", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 1), SMTPCode: 550, Enhanced: "5.1.1", Diagnostic: "user unknown"},
	})
	require.NoError(t, err)
	complained, err := fixture.store.GetContact(ctx, orgA, contacts["ana@example.org"])
	require.NoError(t, err)
	assert.Equal(t, model.ContactComplained, complained.Status)
	bounced, err := fixture.store.GetContact(ctx, orgA, contacts["bo@example.org"])
	require.NoError(t, err)
	assert.Equal(t, model.ContactBounced, bounced.Status)
}
