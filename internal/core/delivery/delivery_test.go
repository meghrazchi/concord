package delivery_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/delivery"
	"github.com/meghrazchi/concord/internal/core/dkim"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const (
	orgID    model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	domID    model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	liveCred model.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	testCred model.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2T"
	msgID    model.MessageID    = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	content                     = "From: billing@acme.com\r\nTo: ana@example.org\r\nSubject: hi\r\n\r\nbody\r\n"
)

var startTime = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

// fakeTransport returns outcomes by local part: "bounce" 550 5.1.1, "policy"
// 550 5.7.1, "later" 451, anything else 250.
type fakeTransport struct {
	mu    sync.Mutex
	err   error
	calls []transport.Envelope
	msgs  [][]byte
	// onSend, when set, runs with the send's context before it answers.
	onSend func(ctx context.Context)
	// during, when set, runs inside Send (results the MTA reports while
	// the dispatcher is still injecting).
	during func(env transport.Envelope)
}

func (f *fakeTransport) Send(ctx context.Context, env transport.Envelope, msg []byte) ([]transport.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onSend != nil {
		f.onSend(ctx)
	}
	if f.err != nil {
		return nil, f.err
	}
	f.calls = append(f.calls, env)
	f.msgs = append(f.msgs, msg)
	if f.during != nil {
		f.during(env)
	}
	out := make([]transport.Result, len(env.To))
	for i, to := range env.To {
		r := transport.Result{Recipient: to, Outcome: transport.OutcomeSent, Code: 250}
		switch {
		case strings.HasPrefix(to, "bounce@"):
			r = transport.Result{Recipient: to, Outcome: transport.OutcomeBounced, Code: 550, Enhanced: "5.1.1", Detail: "no such user"}
		case strings.HasPrefix(to, "policy@"):
			r = transport.Result{Recipient: to, Outcome: transport.OutcomeBounced, Code: 550, Enhanced: "5.7.1", Detail: "policy"}
		case strings.HasPrefix(to, "later@"):
			r = transport.Result{Recipient: to, Outcome: transport.OutcomeDeferred, Code: 451, Enhanced: "4.2.0"}
		}
		out[i] = r
	}
	return out, nil
}

type fixture struct {
	store     *memory.Store
	blobs     *blobmemory.Store
	transport *fakeTransport
	clock     *clock.Manual
	deps      delivery.Deps
	km        *keysmemory.KeyManager
}

func newFixture(t *testing.T, withKey bool) *fixture {
	t.Helper()
	ctx := t.Context()
	fixture := &fixture{store: memory.New(), blobs: blobmemory.New(), transport: &fakeTransport{}, clock: clock.NewManual(startTime)}
	require.NoError(t, fixture.store.CreateOrganization(ctx, model.Organization{ID: orgID, Slug: "acme", DailySendQuota: 10, CreatedAt: startTime}))
	require.NoError(t, fixture.store.CreateDomain(ctx, orgID, model.Domain{ID: domID, OrgID: orgID, Name: "acme.com", Status: model.DomainActive, CreatedAt: startTime}))
	for id, kind := range map[model.CredentialID]model.CredentialKind{liveCred: model.CredentialLive, testCred: model.CredentialTest} {
		require.NoError(t, fixture.store.CreateCredential(ctx, orgID, model.Credential{
			ID: id, OrgID: orgID, Kind: kind, KeyID: string(id)[len(id)-12:], Name: "k", CreatedAt: startTime,
		}))
	}
	keyStore, err := keysmemory.New(rand.Reader)
	require.NoError(t, err)
	fixture.km = keyStore
	if withKey {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		der, err := x509.MarshalPKCS8PrivateKey(priv)
		require.NoError(t, err)
		sealed, err := keyStore.Encrypt(ctx, der, model.DKIMKeyAAD(orgID, domID, "s1", model.DKIMEd25519SHA256))
		require.NoError(t, err)
		require.NoError(t, fixture.store.PutDKIMKey(ctx, orgID, model.DKIMKey{
			OrgID: orgID, DomainID: domID, Selector: "s1", Algorithm: model.DKIMEd25519SHA256,
			PublicKey: priv.Public().(ed25519.PublicKey), PrivateKeySealed: sealed, Status: model.DKIMKeyActive, CreatedAt: startTime,
		}))
	}
	fixture.deps = delivery.Deps{
		Messages: fixture.store, Domains: fixture.store, Credentials: fixture.store, Suppressions: fixture.store, Blobs: fixture.blobs,
		Signer: dkim.NewSigner(fixture.store, keyStore), Transport: fixture.transport, IDs: idgen.New(fixture.clock), Clock: fixture.clock,
		Logger: slog.New(slog.DiscardHandler),
	}
	return fixture
}

func (f *fixture) dispatcher(t *testing.T) *delivery.Dispatcher {
	t.Helper()
	d, err := delivery.New(f.deps)
	require.NoError(t, err)
	return d
}

func (f *fixture) message(t *testing.T, cred model.CredentialID, rcpts ...string) {
	t.Helper()
	m := model.Message{
		ID: msgID, OrgID: orgID, DomainID: domID, CredentialID: cred, Stream: model.StreamTransactional,
		Source: model.SourceREST, From: "billing@acme.com", BlobKey: "mime/" + string(msgID) + ".eml", CreatedAt: startTime,
	}
	for _, r := range rcpts {
		m.Recipients = append(m.Recipients, model.Recipient{Email: r, Type: model.RecipientTo, Status: model.RecipientQueued, LastEventAt: startTime})
	}
	require.NoError(t, f.store.CreateMessage(t.Context(), orgID, m))
	_, err := f.blobs.Put(t.Context(), orgID, m.BlobKey, strings.NewReader(content), 1<<20)
	require.NoError(t, err)
}

func (f *fixture) statuses(t *testing.T) map[string]model.RecipientStatus {
	t.Helper()
	m, err := f.store.GetMessage(t.Context(), orgID, msgID)
	require.NoError(t, err)
	out := map[string]model.RecipientStatus{}
	for _, r := range m.Recipients {
		out[r.Email] = r.Status
	}
	return out
}

func (f *fixture) events(t *testing.T) []model.Event {
	t.Helper()
	p, err := f.store.ListMessageEvents(t.Context(), orgID, msgID, model.PageRequest{Size: 100})
	require.NoError(t, err)
	return p.Items
}

func TestNewRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := delivery.New(delivery.Deps{})
	require.Error(t, err)
}

func TestLiveDelivery(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.message(t, liveCred, "ana@example.org", "bounce@example.org", "policy@example.org", "later@example.org")
	dispatcher := fixture.dispatcher(t)

	err := dispatcher.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional)
	require.ErrorIs(t, err, delivery.ErrDeferred)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, map[string]model.RecipientStatus{
		"ana@example.org": model.RecipientSent, "bounce@example.org": model.RecipientBounced,
		"policy@example.org": model.RecipientBounced, "later@example.org": model.RecipientDeferred,
	}, fixture.statuses(t))
	require.Len(t, fixture.transport.msgs, 1)
	assert.True(t, bytes.HasPrefix(fixture.transport.msgs[0], []byte("DKIM-Signature:")))
	assert.True(t, bytes.HasSuffix(fixture.transport.msgs[0], []byte(content)))
	assert.Equal(t, "billing@acme.com", fixture.transport.calls[0].From)

	// Only hard bounces (5.1.x) are suppressed.
	_, err = fixture.store.FindSuppression(t.Context(), orgID, "bounce@example.org", model.StreamTransactional)
	require.NoError(t, err)
	_, err = fixture.store.FindSuppression(t.Context(), orgID, "policy@example.org", model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrNotFound)

	// The retry only attempts the deferred recipient.
	fixture.clock.Advance(time.Minute)
	require.ErrorIs(t, dispatcher.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrDeferred)
	assert.Equal(t, []string{"later@example.org"}, fixture.transport.calls[1].To)

	var detail string
	for _, e := range fixture.events(t) {
		if e.Recipient == "bounce@example.org" {
			detail = e.Detail
			assert.Equal(t, 550, e.SMTPCode)
		}
	}
	assert.Equal(t, "5.1.1 no such user", detail)
}

// TestDeliveryWithoutCredential: a message submitted with an OAuth access
// token has no credential and is delivered live.
func TestDeliveryWithoutCredential(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.message(t, "", "ana@example.org")
	require.NoError(t, f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	require.Len(t, f.transport.calls, 1, "live, not sandboxed")
	assert.Equal(t, map[string]model.RecipientStatus{"ana@example.org": model.RecipientSent}, f.statuses(t))
}

func TestNothingPending(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.message(t, liveCred, "ana@example.org")
	d := f.dispatcher(t)
	require.NoError(t, d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	require.NoError(t, d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	assert.Len(t, f.transport.calls, 1, "a redelivered dispatch sends nothing twice")
}

func TestSandbox(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, false) // sandbox works without DKIM keys
	fixture.message(t, testCred, "delivered@sandbox.concord.dev", "Bounce@sandbox.concord.dev", "defer@sandbox.concord.dev",
		"complaint@sandbox.concord.dev", "ana@example.org")
	require.NoError(t, fixture.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	assert.Empty(t, fixture.transport.calls, "sandbox messages never leave the process")
	assert.Equal(t, map[string]model.RecipientStatus{
		"delivered@sandbox.concord.dev": model.RecipientDelivered, "Bounce@sandbox.concord.dev": model.RecipientBounced,
		"defer@sandbox.concord.dev": model.RecipientDelivered, "complaint@sandbox.concord.dev": model.RecipientComplained,
		"ana@example.org": model.RecipientDelivered,
	}, fixture.statuses(t))
	var deferThenDeliver []model.EventType
	for _, e := range fixture.events(t) {
		if e.Recipient == "defer@sandbox.concord.dev" {
			deferThenDeliver = append(deferThenDeliver, e.Type)
		}
	}
	assert.Equal(t, []model.EventType{model.EventDeferred, model.EventDelivered}, deferThenDeliver)
	s, err := fixture.store.FindSuppression(t.Context(), orgID, "Bounce@sandbox.concord.dev", model.StreamMarketing)
	require.NoError(t, err)
	assert.Equal(t, "sandbox", s.Detail)
}

func TestDKIMRequired(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	f.message(t, liveCred, "ana@example.org")
	err := f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional)
	require.ErrorIs(t, err, dkim.ErrNoActiveKey)
	assert.Empty(t, f.transport.calls)

	f.deps.AllowUnsigned = true
	require.NoError(t, f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	assert.Equal(t, content, string(f.transport.msgs[0]))
}

type failingSuppressions struct{}

func (failingSuppressions) AddSuppression(context.Context, model.OrgID, model.Suppression) error {
	return errors.New("down")
}

func TestFailures(t *testing.T) {
	t.Parallel()
	boom := errors.New("relay down")
	cases := []struct {
		name  string
		setup func(*testing.T, *fixture)
		want  error
	}{
		{"message missing", func(t *testing.T, _ *fixture) { t.Helper() }, model.ErrNotFound},
		{"transport", func(t *testing.T, f *fixture) {
			t.Helper()
			f.message(t, liveCred, "ana@example.org")
			f.transport.err = boom
		}, boom},
		{"credential missing", func(t *testing.T, f *fixture) {
			t.Helper()
			f.message(t, "key_01JE5Z3W3Q8V7K2N4M6P8R0T2Z", "ana@example.org")
		}, model.ErrNotFound},
		{"blob missing", func(t *testing.T, f *fixture) {
			t.Helper()
			f.message(t, liveCred, "ana@example.org")
			require.NoError(t, f.blobs.Delete(t.Context(), orgID, "mime/"+string(msgID)+".eml"))
		}, model.ErrNotFound},
		{"content too large", func(t *testing.T, f *fixture) {
			t.Helper()
			f.message(t, liveCred, "ana@example.org")
			f.deps.MaxMessageBytes = 10
		}, model.ErrInvalid},
		{"no blob key", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, f.store.CreateMessage(t.Context(), orgID, model.Message{
				ID: msgID, OrgID: orgID, DomainID: domID, CredentialID: liveCred, Stream: model.StreamTransactional,
				Recipients: []model.Recipient{{Email: "a@b.org", Status: model.RecipientQueued}}, CreatedAt: startTime,
			}))
		}, model.ErrNotFound},
		{"domain missing", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, f.store.CreateMessage(t.Context(), orgID, model.Message{
				ID: msgID, OrgID: orgID, DomainID: "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2Z", CredentialID: liveCred,
				Stream: model.StreamTransactional, BlobKey: "k", CreatedAt: startTime,
				Recipients: []model.Recipient{{Email: "a@b.org", Status: model.RecipientQueued}},
			}))
			_, err := f.blobs.Put(t.Context(), orgID, "k", strings.NewReader(content), 1<<20)
			require.NoError(t, err)
		}, model.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			tc.setup(t, f)
			err := f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestSuppressionFailureIsNotFatal(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.message(t, liveCred, "bounce@example.org")
	f.deps.Suppressions = failingSuppressions{}
	require.NoError(t, f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	assert.Equal(t, model.RecipientBounced, f.statuses(t)["bounce@example.org"])
}

func TestExhaustedEvents(t *testing.T) {
	t.Parallel()
	m := &model.Message{ID: msgID, OrgID: orgID, Recipients: []model.Recipient{
		{Email: "a@x.org", Status: model.RecipientDeferred},
		{Email: "b@x.org", Status: model.RecipientSent},
		{Email: "c@x.org", Status: model.RecipientQueued},
	}}
	events, err := delivery.ExhaustedEvents(m, idgen.New(clock.NewManual(startTime)), startTime, 8)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, model.EventBounced, events[0].Type)
	assert.Equal(t, "c@x.org", events[1].Recipient)
	assert.Contains(t, events[0].Detail, "8 attempts")
}

func TestDispatchPassesMessageMetadata(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.deps.Organizations = fixture.store
	fixture.message(t, liveCred, "a@example.org", "later@example.org", "b@example.org")
	d := fixture.dispatcher(t)
	require.ErrorIs(t, d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrDeferred)
	// The deferred recipient is retried alone, with its original position.
	require.ErrorIs(t, d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrDeferred)
	require.Len(t, fixture.transport.calls, 2)
	first := fixture.transport.calls[0]
	assert.Equal(t, orgID, first.OrgID)
	assert.Equal(t, msgID, first.MessageID)
	assert.Equal(t, model.StreamTransactional, first.Stream)
	assert.Equal(t, model.TrustTier(""), first.Tier, "the fixture organization has no tier")
	assert.Equal(t, []int{0, 1, 2}, first.Positions)
	assert.Equal(t, "acme.com", first.Domain, "the verified domain names the return-path host")
	assert.Equal(t, []string{"later@example.org"}, fixture.transport.calls[1].To)
	assert.Equal(t, []int{1}, fixture.transport.calls[1].Positions)
}

type failingOrgs struct{}

func (failingOrgs) GetOrganization(context.Context, model.OrgID) (model.Organization, error) {
	return model.Organization{}, model.ErrUnavailable
}

func TestDispatchOrganizationUnavailable(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.deps.Organizations = failingOrgs{}
	f.message(t, liveCred, "a@example.org")
	err := f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Empty(t, f.transport.calls)
}

// mtaEvent is an event as DeliveryEventService records it.
func mtaEvent(typ model.EventType, rcpt string, n byte, at time.Time) model.Event {
	return model.Event{
		ID: model.NewEventID(model.UUID{0xee, n}), OrgID: orgID, MessageID: msgID, Type: typ,
		Recipient: rcpt, SMTPCode: 250, OccurredAt: at,
	}
}

// TestMTAResultDuringDispatchIsKept guards the race between the
// dispatcher's "sent" events, stamped after every recipient was injected,
// and MTA results recorded meanwhile.
func TestMTAResultDuringDispatchIsKept(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.message(t, liveCred, "ana@example.org", "bo@example.org")
	fixture.transport.during = func(transport.Envelope) {
		// KumoMTA delivers ana while bo is still being injected.
		require.NoError(t, fixture.store.AppendEvents(context.Background(), orgID, []model.Event{
			mtaEvent(model.EventDelivered, "ana@example.org", 1, startTime.Add(time.Second)),
		}))
		fixture.clock.Advance(2 * time.Second)
	}
	require.NoError(t, fixture.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	assert.Equal(t, map[string]model.RecipientStatus{
		"ana@example.org": model.RecipientDelivered, "bo@example.org": model.RecipientSent,
	}, fixture.statuses(t))
}

// TestMTADeferralIsNotInjectedAgain guards against a second copy: a
// recipient the MTA deferred is in the MTA's retry queue, so an outbox retry
// for another recipient must not inject it again.
func TestMTADeferralIsNotInjectedAgain(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.message(t, liveCred, "later@example.org", "bo@example.org")
	d := fixture.dispatcher(t)
	require.ErrorIs(t, d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrDeferred)
	fixture.clock.Advance(time.Minute)
	require.NoError(t, fixture.store.AppendEvents(t.Context(), orgID, []model.Event{
		mtaEvent(model.EventDeferred, "bo@example.org", 2, fixture.clock.Now()),
	}))
	assert.Equal(t, model.RecipientSent, fixture.statuses(t)["bo@example.org"])
	fixture.clock.Advance(time.Minute)
	require.ErrorIs(t, d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrDeferred)
	require.Len(t, fixture.transport.calls, 2)
	assert.Equal(t, []string{"later@example.org"}, fixture.transport.calls[1].To, "only the core's own deferral is retried")
}

func TestHardBounceMovesTheContactToBounced(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	contacts := fixture.store.Stores().Contacts
	for _, address := range []string{"bounce@example.org", "ana@example.org"} {
		_, err := contacts.UpsertContacts(t.Context(), orgID, []model.ContactUpsert{{
			ID: model.NewContactID(model.UUID{1, byte(len(address))}), Email: address, Status: model.ContactSubscribed,
			Consent: model.Consent{Source: "signup_form", At: startTime}, DoubleOptInAt: startTime, At: startTime,
		}})
		require.NoError(t, err)
	}
	fixture.deps.Contacts = contacts
	fixture.message(t, liveCred, "ana@example.org", "bounce@example.org")

	require.NoError(t, fixture.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))

	bounced, err := contacts.FindContactByEmail(t.Context(), orgID, "bounce@example.org")
	require.NoError(t, err)
	assert.Equal(t, model.ContactBounced, bounced.Status)
	delivered, err := contacts.FindContactByEmail(t.Context(), orgID, "ana@example.org")
	require.NoError(t, err)
	assert.Equal(t, model.ContactSubscribed, delivered.Status, "only the bounced address moves")
}
