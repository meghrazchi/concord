package unsubscribe_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const (
	orgA  model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	orgB  model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	domA  model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	msgA  model.MessageID    = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	ghost model.MessageID    = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2G"
	cred  model.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
)

var startTime = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

type fixture struct {
	store  *memory.Store
	codec  *unsubscribe.Codec
	svc    *unsubscribe.Service
	logs   *bytes.Buffer
	reader *sdkmetric.ManualReader
}

// newFixture seeds a memory store; wrap, when set, builds the transactor
// the service uses over it.
func newFixture(t *testing.T, wrap func(*memory.Store) ports.Transactor) *fixture {
	t.Helper()
	ctx := t.Context()
	fixture := &fixture{store: memory.New(), codec: codec(t, secretA), logs: &bytes.Buffer{}, reader: sdkmetric.NewManualReader()}
	require.NoError(t, fixture.store.CreateOrganization(ctx, model.Organization{ID: orgA, Slug: "a", CreatedAt: startTime}))
	require.NoError(t, fixture.store.CreateOrganization(ctx, model.Organization{ID: orgB, Slug: "b", CreatedAt: startTime}))
	require.NoError(t, fixture.store.CreateDomain(ctx, orgA, model.Domain{ID: domA, OrgID: orgA, Name: "acme.test", Status: model.DomainActive, CreatedAt: startTime}))
	m := model.Message{ID: msgA, OrgID: orgA, DomainID: domA, CredentialID: cred, Stream: model.StreamMarketing, Source: model.SourceREST, From: "news@acme.test", CreatedAt: startTime}
	for _, r := range []string{"ana@example.org", "bo@example.org"} {
		m.Recipients = append(m.Recipients, model.Recipient{Email: r, Type: model.RecipientTo, Status: model.RecipientSent, LastEventAt: startTime})
	}
	require.NoError(t, fixture.store.CreateMessage(ctx, orgA, m))
	var tx ports.Transactor = fixture.store
	if wrap != nil {
		tx = wrap(fixture.store)
	}
	clk := clock.NewManual(startTime)
	ids := idgen.New(clk)
	svc, err := unsubscribe.NewService(unsubscribe.Deps{
		Tx: tx, Codec: fixture.codec, IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk),
		Logger: slog.New(slog.NewJSONHandler(fixture.logs, nil)), Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(fixture.reader)).Meter("t"),
	})
	require.NoError(t, err)
	fixture.svc = svc
	return fixture
}

func (f *fixture) token(t *testing.T, org model.OrgID, msg model.MessageID, idx int, s model.Stream) string {
	t.Helper()
	tok, err := f.codec.Encode(unsubscribe.Token{OrgID: org, MessageID: msg, Recipient: idx, Stream: s})
	require.NoError(t, err)
	return tok
}

func (f *fixture) events(t *testing.T) []model.Event {
	t.Helper()
	p, err := f.store.ListMessageEvents(t.Context(), orgA, msgA, model.PageRequest{Size: 100})
	require.NoError(t, err)
	return p.Items
}

func (f *fixture) counts(t *testing.T) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(t.Context(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				op, _ := dp.Attributes.Value("operation")
				oc, _ := dp.Attributes.Value("outcome")
				out[op.AsString()+"/"+oc.AsString()] += dp.Value
			}
		}
	}
	return out
}

func TestUnsubscribeRecordsOnce(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, nil)
	ctx := t.Context()
	tok := fixture.token(t, orgA, msgA, 1, model.StreamMarketing)

	require.NoError(t, fixture.svc.Check(ctx, tok))
	_, err := fixture.store.FindSuppression(ctx, orgA, "bo@example.org", model.StreamMarketing)
	require.ErrorIs(t, err, model.ErrNotFound, "a check never unsubscribes")

	already, err := fixture.svc.Unsubscribe(ctx, tok, "req_1")
	require.NoError(t, err)
	assert.False(t, already)
	sup, err := fixture.store.FindSuppression(ctx, orgA, "bo@example.org", model.StreamMarketing)
	require.NoError(t, err)
	assert.Equal(t, model.SuppressUnsubscribed, sup.Reason)
	assert.Equal(t, model.StreamMarketing, sup.Stream)
	_, err = fixture.store.FindSuppression(ctx, orgA, "bo@example.org", model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrNotFound, "only the token's stream is suppressed")
	_, err = fixture.store.FindSuppression(ctx, orgA, "ana@example.org", model.StreamMarketing)
	require.ErrorIs(t, err, model.ErrNotFound, "only the token's recipient is suppressed")

	evs := fixture.events(t)
	require.Len(t, evs, 1)
	assert.Equal(t, model.EventUnsubscribed, evs[0].Type)
	assert.Equal(t, "bo@example.org", evs[0].Recipient)
	auditPage, err := fixture.store.ListAudit(ctx, orgA, model.AuditFilter{}, model.PageRequest{Size: 10})
	require.NoError(t, err)
	require.Len(t, auditPage.Items, 1)
	assert.Equal(t, unsubscribe.ActionUnsubscribe, auditPage.Items[0].Action)
	assert.Equal(t, model.ActorSystem, auditPage.Items[0].ActorType)
	assert.Equal(t, "req_1", auditPage.Items[0].RequestID)

	// Idempotent: a repeat changes nothing.
	already, err = fixture.svc.Unsubscribe(ctx, tok, "")
	require.NoError(t, err)
	assert.True(t, already)
	assert.Len(t, fixture.events(t), 1)
	auditPage, err = fixture.store.ListAudit(ctx, orgA, model.AuditFilter{}, model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Len(t, auditPage.Items, 1)

	assert.NotContains(t, fixture.logs.String(), "bo@example.org", "no address in logs")
	assert.NotContains(t, fixture.logs.String(), tok, "no token in logs")
	assert.Equal(t, map[string]int64{"check/valid": 1, "unsubscribe/recorded": 1, "unsubscribe/already": 1}, fixture.counts(t))
}

// TestTokenStreamSelectsTheSuppression: the stream comes from the token,
// so a transactional token suppresses transactional mail only.
func TestTokenStreamSelectsTheSuppression(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	ctx := t.Context()
	_, err := f.svc.Unsubscribe(ctx, f.token(t, orgA, msgA, 1, model.StreamTransactional), "")
	require.NoError(t, err)
	sup, err := f.store.FindSuppression(ctx, orgA, "bo@example.org", model.StreamTransactional)
	require.NoError(t, err)
	assert.Equal(t, model.StreamTransactional, sup.Stream)
	_, err = f.store.FindSuppression(ctx, orgA, "bo@example.org", model.StreamMarketing)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestExistingSuppressionIsAlready(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	ctx := t.Context()
	require.NoError(t, f.store.AddSuppression(ctx, orgA, model.Suppression{
		ID: "sup_01JE5Z3W3Q8V7K2N4M6P8R0T2A", OrgID: orgA, Email: "ana@example.org",
		Reason: model.SuppressManual, Stream: model.StreamAll, CreatedAt: startTime,
	}))
	already, err := f.svc.Unsubscribe(ctx, f.token(t, orgA, msgA, 0, model.StreamMarketing), "")
	require.NoError(t, err)
	assert.True(t, already)
	assert.Empty(t, f.events(t))
}

func TestUnknownTokensAreOneAnswer(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, nil)
	ctx := t.Context()
	other := codec(t, secretB)
	forged, err := other.Encode(unsubscribe.Token{OrgID: orgA, MessageID: msgA, Recipient: 0, Stream: model.StreamMarketing})
	require.NoError(t, err)
	for name, tok := range map[string]string{
		"empty":           "",
		"garbage":         "not-a-token",
		"too long":        strings.Repeat("A", unsubscribe.MaxTokenBytes+1),
		"other keyring":   forged,
		"unknown message": fixture.token(t, orgA, ghost, 0, model.StreamMarketing),
		"unknown rcpt":    fixture.token(t, orgA, msgA, 7, model.StreamMarketing),
		"other tenant":    fixture.token(t, orgB, msgA, 0, model.StreamMarketing),
	} {
		_, err := fixture.svc.Unsubscribe(ctx, tok, "")
		require.ErrorIs(t, err, model.ErrNotFound, name)
		require.NotErrorIs(t, err, model.ErrInvalid, name)
		assert.Equal(t, "unsubscribe: unknown token: not found", err.Error(), "%s: one message for every unknown token", name)
	}
	require.ErrorIs(t, fixture.svc.Check(ctx, forged), model.ErrNotFound)
	require.NoError(t, fixture.svc.Check(ctx, fixture.token(t, orgA, ghost, 0, model.StreamMarketing)),
		"a check is cryptographic only: it reads nothing")
	assert.Empty(t, fixture.events(t))
	_, err = fixture.store.FindSuppression(ctx, orgA, "ana@example.org", model.StreamMarketing)
	require.ErrorIs(t, err, model.ErrNotFound)

	_, err = fixture.svc.Unsubscribe(ctx, fixture.token(t, orgA, msgA, 0, model.StreamMarketing), "bad id with spaces")
	require.ErrorIs(t, err, model.ErrInvalid)
}

// failingTx fails every transaction.
type failingTx struct{}

func (failingTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return model.ErrUnavailable
}

func TestStoreFailureIsRetryable(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(*memory.Store) ports.Transactor { return failingTx{} })
	_, err := f.svc.Unsubscribe(t.Context(), f.token(t, orgA, msgA, 0, model.StreamMarketing), "")
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.NotErrorIs(t, err, model.ErrNotFound)
	assert.Equal(t, int64(1), f.counts(t)["unsubscribe/error"])
}

// failingStores wraps the memory stores with failing writes.
type failingStores struct {
	inner                 ports.Transactor
	findErr, addErr       error
	appendErr, auditErr   error
	contactErr            error
	conflictOnSuppression bool
}

type supWrap struct {
	ports.SuppressionStore
	s *failingStores
}

func (w supWrap) FindSuppression(ctx context.Context, org model.OrgID, email string, st model.Stream) (model.Suppression, error) {
	if w.s.findErr != nil {
		return model.Suppression{}, w.s.findErr
	}
	return w.SuppressionStore.FindSuppression(ctx, org, email, st)
}

func (w supWrap) AddSuppression(ctx context.Context, org model.OrgID, s model.Suppression) error {
	if w.s.conflictOnSuppression {
		return model.ErrConflict
	}
	if w.s.addErr != nil {
		return w.s.addErr
	}
	return w.SuppressionStore.AddSuppression(ctx, org, s)
}

type msgWrap struct {
	ports.MessageStore
	s *failingStores
}

func (w msgWrap) AppendEvents(ctx context.Context, org model.OrgID, evs []model.Event) error {
	if w.s.appendErr != nil {
		return w.s.appendErr
	}
	return w.MessageStore.AppendEvents(ctx, org, evs)
}

type auditWrap struct {
	ports.AuditStore
	s *failingStores
}

func (w auditWrap) AppendAudit(ctx context.Context, org model.OrgID, e model.AuditEvent) error {
	if w.s.auditErr != nil {
		return w.s.auditErr
	}
	return w.AuditStore.AppendAudit(ctx, org, e)
}

type contactWrap struct {
	ports.ContactStore
	s *failingStores
}

func (w contactWrap) SetContactStatusByEmail(ctx context.Context, org model.OrgID, email string, status model.ContactStatus, at time.Time) (bool, error) {
	if w.s.contactErr != nil {
		return false, w.s.contactErr
	}
	return w.ContactStore.SetContactStatusByEmail(ctx, org, email, status, at)
}

func (s *failingStores) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	return s.inner.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		tx.Suppressions = supWrap{tx.Suppressions, s}
		tx.Messages = msgWrap{tx.Messages, s}
		tx.Audit = auditWrap{tx.Audit, s}
		tx.Contacts = contactWrap{tx.Contacts, s}
		return fn(ctx, tx)
	})
}

func TestWriteFailuresRollBack(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	for name, set := range map[string]func(*failingStores){
		"find":    func(s *failingStores) { s.findErr = boom },
		"add":     func(s *failingStores) { s.addErr = boom },
		"append":  func(s *failingStores) { s.appendErr = boom },
		"audit":   func(s *failingStores) { s.auditErr = boom },
		"contact": func(s *failingStores) { s.contactErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fs := &failingStores{}
			set(fs)
			f := newFixture(t, func(s *memory.Store) ports.Transactor { fs.inner = s; return fs })
			_, err := f.svc.Unsubscribe(t.Context(), f.token(t, orgA, msgA, 0, model.StreamMarketing), "")
			require.ErrorIs(t, err, boom)
			_, err = f.store.FindSuppression(t.Context(), orgA, "ana@example.org", model.StreamMarketing)
			require.ErrorIs(t, err, model.ErrNotFound, "nothing is committed")
			assert.Empty(t, f.events(t))
		})
	}
	t.Run("concurrent winner", func(t *testing.T) {
		t.Parallel()
		fs := &failingStores{conflictOnSuppression: true}
		f := newFixture(t, func(s *memory.Store) ports.Transactor { fs.inner = s; return fs })
		already, err := f.svc.Unsubscribe(t.Context(), f.token(t, orgA, msgA, 0, model.StreamMarketing), "")
		require.NoError(t, err)
		assert.True(t, already)
		assert.Empty(t, f.events(t))
	})
}

func TestConcurrentRequestsRecordOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	tok := f.token(t, orgA, msgA, 0, model.StreamMarketing)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := f.svc.Unsubscribe(t.Context(), tok, "")
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Len(t, f.events(t), 1)
}

// TestUnsubscribeEnqueuesWebhook: through the webhook fan-out, the
// unsubscribed event enqueues email.unsubscribed for a subscribed endpoint.
func TestUnsubscribeEnqueuesWebhook(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	fixture := newFixture(t, func(s *memory.Store) ports.Transactor {
		_, tx := webhook.NewFanout(idgen.New(clk), clk).Wrap(s.Stores(), s)
		return tx
	})
	ctx := t.Context()
	require.NoError(t, fixture.store.CreateWebhookEndpoint(ctx, orgA, model.WebhookEndpoint{
		ID: "whk_01JE5Z3W3Q8V7K2N4M6P8R0T2A", OrgID: orgA, URL: "https://hooks.example.org/x",
		Events: []model.WebhookEventType{model.WebhookEmailUnsubscribed}, SecretSealed: []byte("sealed"),
		Active: true, CreatedAt: startTime,
	}))
	_, err := fixture.svc.Unsubscribe(ctx, fixture.token(t, orgA, msgA, 0, model.StreamMarketing), "")
	require.NoError(t, err)
	page, err := fixture.store.ListWebhookDeliveries(ctx, orgA, "whk_01JE5Z3W3Q8V7K2N4M6P8R0T2A", model.PageRequest{Size: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, model.WebhookEmailUnsubscribed, page.Items[0].EventType)
}

func TestNewServiceRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := unsubscribe.NewService(unsubscribe.Deps{})
	require.Error(t, err)
}

func TestUnsubscribeMovesTheContact(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, nil)
	ctx := t.Context()
	seed := func(email string) model.Contact {
		u, err := idgen.New(clock.NewManual(startTime)).NewUUID()
		require.NoError(t, err)
		res, err := fixture.store.UpsertContacts(ctx, orgA, []model.ContactUpsert{{
			ID: model.NewContactID(u), Email: email, Status: model.ContactSubscribed, At: startTime,
			Consent: model.Consent{Source: "signup_form", At: startTime},
		}})
		require.NoError(t, err)
		return res[0].Contact
	}
	bo, ana := seed("bo@example.org"), seed("ana@example.org")

	_, err := fixture.svc.Unsubscribe(ctx, fixture.token(t, orgA, msgA, 1, model.StreamMarketing), "")
	require.NoError(t, err)
	got, err := fixture.store.GetContact(ctx, orgA, bo.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ContactUnsubscribed, got.Status)
	got, err = fixture.store.GetContact(ctx, orgA, ana.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ContactSubscribed, got.Status, "only the recipient of the token moves")

	_, err = fixture.svc.Unsubscribe(ctx, fixture.token(t, orgA, msgA, 0, model.StreamTransactional), "")
	require.NoError(t, err)
	got, err = fixture.store.GetContact(ctx, orgA, ana.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ContactSubscribed, got.Status, "a transactional opt-out does not touch the marketing contact")
}
