package postgres

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// fixture holds valid entities of one organization.
type fixture struct {
	org   model.OrgID
	now   time.Time
	cred  model.Credential
	dom   model.Domain
	msg   model.Message
	sup   model.Suppression
	key   model.DKIMKey
	event model.Event
	audit model.AuditEvent
	entry model.OutboxEntry
	res   model.IdempotencyRecord
	hook  model.WebhookEndpoint
	whd   model.WebhookDelivery
	dnc   model.DNSConnection
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	org := model.NewOrgID(uuid7(t))
	now := time.Now().UTC()
	f := fixture{org: org, now: now}
	f.cred = model.Credential{
		ID: model.NewCredentialID(uuid7(t)), OrgID: org, KeyID: "k", Kind: model.CredentialLive,
		Scopes: []model.Scope{model.ScopeSendTx}, DomainID: model.NewDomainID(uuid7(t)), CreatedAt: now,
	}
	f.dom = model.Domain{ID: model.NewDomainID(uuid7(t)), OrgID: org, Name: "d.example", CreatedAt: now}
	f.msg = model.Message{
		ID: model.NewMessageID(uuid7(t)), OrgID: org, Stream: model.StreamTransactional, CreatedAt: now,
		DomainID: f.dom.ID, CredentialID: f.cred.ID, Tags: []string{"t"},
		Recipients: []model.Recipient{{Email: "a@example.org", Type: model.RecipientTo}},
	}
	f.sup = model.Suppression{ID: model.NewSuppressionID(uuid7(t)), OrgID: org, Email: "a@example.org", Reason: model.SuppressManual, CreatedAt: now}
	f.key = model.DKIMKey{
		OrgID: org, DomainID: f.dom.ID, Selector: "s", Algorithm: model.DKIMRSASHA256,
		PublicKey: []byte{1}, PrivateKeySealed: []byte{1}, Status: model.DKIMKeyActive, CreatedAt: now,
	}
	f.event = model.Event{ID: model.NewEventID(uuid7(t)), OrgID: org, MessageID: f.msg.ID, Type: model.EventSent, SMTPCode: 250, OccurredAt: now}
	f.audit = model.AuditEvent{ID: model.NewAuditEventID(uuid7(t)), OrgID: org, ActorType: model.ActorSystem, OccurredAt: now}
	f.entry = model.OutboxEntry{OrgID: org, MessageID: f.msg.ID, Stream: model.StreamTransactional, CreatedAt: now}
	f.res = model.IdempotencyRecord{OrgID: org, Operation: "Op", Key: "k", CreatedAt: now}
	f.hook = model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(uuid7(t)), OrgID: org, URL: "https://h.example/x",
		Events: []model.WebhookEventType{model.WebhookEmailSent}, SecretSealed: []byte{1}, Active: true, CreatedAt: now,
	}
	f.whd = model.WebhookDelivery{
		ID: model.NewWebhookDeliveryID(uuid7(t)), OrgID: org, EndpointID: f.hook.ID, EventID: f.event.ID,
		EventType: model.WebhookEmailSent, Payload: []byte(`{}`), Status: model.WebhookPending, CreatedAt: now, NextRetryAt: now,
	}
	f.dnc = model.DNSConnection{
		ID: model.NewDNSConnectionID(uuid7(t)), OrgID: org, DomainID: f.dom.ID, Provider: "cloudflare", Zone: "d.example",
		CredentialsSealed: []byte{1}, Status: model.DNSConnectionActive, CreatedAt: now,
	}
	return f
}

// txView returns a transaction view of org over a fake transaction.
func txView(t *testing.T, org model.OrgID, tx *fakeTx) ports.Stores {
	t.Helper()
	v := &view{s: offlineStore(t), tx: tx, tenant: org, done: new(atomic.Bool)}
	return v.stores()
}

// calls runs every port method once and returns the errors by name.
func calls(ctx context.Context, st ports.Stores, f *fixture) map[string]error {
	errs := map[string]error{}
	_, errs["get org"] = st.Organizations.GetOrganization(ctx, f.org)
	errs["create cred"] = st.Credentials.CreateCredential(ctx, f.org, f.cred)
	_, errs["get cred"] = st.Credentials.GetCredential(ctx, f.org, f.cred.ID)
	_, errs["key lookup"] = st.Credentials.GetCredentialByKeyID(ctx, "k")
	_, errs["revoke"] = st.Credentials.RevokeCredential(ctx, f.org, f.cred.ID, f.now)
	errs["touch"] = st.Credentials.TouchCredential(ctx, f.org, f.cred.ID, f.now)
	_, errs["list creds"] = st.Credentials.ListCredentials(ctx, f.org, true, model.PageRequest{})
	errs["create domain"] = st.Domains.CreateDomain(ctx, f.org, f.dom)
	_, errs["get domain"] = st.Domains.GetDomain(ctx, f.org, f.dom.ID)
	_, errs["get domain by name"] = st.Domains.GetDomainByName(ctx, f.org, f.dom.Name)
	_, errs["list domains"] = st.Domains.ListDomains(ctx, f.org, model.PageRequest{})
	_, errs["update domain"] = st.Domains.UpdateDomainStatus(ctx, f.org, f.dom.ID, model.DomainActive, f.now)
	errs["put checks"] = st.Domains.PutDNSChecks(ctx, f.org, f.dom.ID, []model.DNSCheck{{Status: model.DNSCheckVerified, CheckedAt: f.now}})
	_, errs["list checks"] = st.Domains.ListDNSChecks(ctx, f.org, f.dom.ID)
	errs["put dkim"] = st.Domains.PutDKIMKey(ctx, f.org, f.key)
	_, errs["list dkim"] = st.Domains.ListDKIMKeys(ctx, f.org, f.dom.ID)
	_, errs["claim domains"] = st.Domains.ClaimDomainChecks(ctx, f.now, time.Minute, f.now, 5)
	errs["schedule check"] = st.Domains.ScheduleDomainCheck(ctx, f.org, f.dom.ID,
		model.DomainCheckSchedule{Claim: f.now, CheckedAt: f.now, NextCheckAt: f.now})
	errs["add sup"] = st.Suppressions.AddSuppression(ctx, f.org, f.sup)
	_, errs["find sup"] = st.Suppressions.FindSuppression(ctx, f.org, f.sup.Email, model.StreamAll)
	_, errs["find sups"] = st.Suppressions.FindSuppressions(ctx, f.org, []string{f.sup.Email}, model.StreamAll)
	errs["remove sup"] = st.Suppressions.RemoveSuppression(ctx, f.org, f.sup.Email, model.StreamAll)
	_, errs["list sups"] = st.Suppressions.ListSuppressions(ctx, f.org, model.SuppressionFilter{}, model.PageRequest{})
	global := f.sup
	global.OrgID = ""
	errs["add global"] = st.Suppressions.AddGlobalSuppression(ctx, global)
	errs["remove global"] = st.Suppressions.RemoveGlobalSuppression(ctx, global.Email)
	errs["create msg"] = st.Messages.CreateMessage(ctx, f.org, f.msg)
	_, errs["get msg"] = st.Messages.GetMessage(ctx, f.org, f.msg.ID)
	errs["append"] = st.Messages.AppendEvents(ctx, f.org, []model.Event{f.event})
	_, errs["list events"] = st.Messages.ListMessageEvents(ctx, f.org, f.msg.ID, model.PageRequest{})
	_, _, errs["reserve"] = st.Idempotency.Reserve(ctx, f.org, "Op", "k", model.RequestHash{}, f.now, time.Minute)
	errs["complete"] = st.Idempotency.Complete(ctx, f.org, f.res, "r", nil, f.now, time.Hour)
	errs["release"] = st.Idempotency.Release(ctx, f.org, f.res)
	errs["append audit"] = st.Audit.AppendAudit(ctx, f.org, f.audit)
	_, errs["list audit"] = st.Audit.ListAudit(ctx, f.org, model.PageRequest{})
	errs["enqueue"] = st.Outbox.Enqueue(ctx, f.org, f.entry)
	_, errs["claim"] = st.Outbox.Claim(ctx, f.now, time.Minute, 5)
	errs["ack"] = st.Outbox.Ack(ctx, f.org, f.msg.ID)
	errs["create org"] = st.Organizations.CreateOrganization(ctx, model.Organization{ID: f.org, Slug: "s", CreatedAt: f.now})
	webhookCalls(ctx, st, f, errs)
	dnsConnectionCalls(ctx, st, f, errs)
	return errs
}

func TestTransactionViewWithoutRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tx := newFakeTx()
	errs := calls(t.Context(), txView(t, f.org, tx), &f)
	ok := []string{
		"create cred", "list creds", "create domain", "list domains", "put dkim", "add sup", "find sups",
		"list sups", "create msg", "list audit", "enqueue", "claim", "create org", "claim domains",
		"list endpoints", "subscribed", "claim deliveries", // create endpoint: its count finds no row
		"create dns connection", "list dns connections", "release dns apply lease",
	}
	for _, name := range ok {
		require.NoError(t, errs[name], name)
		delete(errs, name)
	}
	require.ErrorIs(t, errs["reserve"], model.ErrUnavailable, "a key that keeps disappearing")
	delete(errs, "reserve")
	require.ErrorIs(t, errs["acquire dns apply lease"], model.ErrConflict, "no row: another holder's live lease")
	delete(errs, "acquire dns apply lease")
	for name, err := range errs {
		require.ErrorIs(t, err, model.ErrNotFound, name)
	}
	assert.Positive(t, tx.commits.Load(), "writes release their savepoint")
}

func TestTransactionViewWithRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tx := newFakeTx()
	tx.rowErr, tx.rows = nil, 1
	errs := calls(t.Context(), txView(t, f.org, tx), &f)
	// Existence checks scan false and counts scan zero.
	for _, name := range []string{
		"put checks", "list checks", "list dkim", "append", "list events", "append audit", "add global", "remove global",
		"enqueue deliveries", "list deliveries",
	} {
		require.ErrorIs(t, errs[name], model.ErrNotFound, name)
		delete(errs, name)
	}
	for name, err := range errs {
		require.NoError(t, err, name)
	}
}

func TestTransactionViewWriteFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	boom := errors.New("boom")

	tx := newFakeTx()
	tx.execErr = boom
	st := txView(t, f.org, tx)
	require.ErrorIs(t, st.Credentials.CreateCredential(t.Context(), f.org, f.cred), boom)
	require.ErrorIs(t, st.Messages.CreateMessage(t.Context(), f.org, f.msg), boom)
	assert.Equal(t, int64(2), tx.rollback.Load(), "failed writes roll back to their savepoint")

	tx = newFakeTx()
	tx.beginErr = boom
	require.ErrorIs(t, txView(t, f.org, tx).Credentials.CreateCredential(t.Context(), f.org, f.cred), boom)
}

func TestTransactionViewScope(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	other := newFixture(t)
	v := &view{s: offlineStore(t), tx: newFakeTx(), tenant: f.org, done: new(atomic.Bool)}
	errs := calls(t.Context(), v.stores(), &other)
	for _, name := range []string{"key lookup", "claim", "claim deliveries", "claim domains"} { // platform calls see only the tenant (SQL side)
		delete(errs, name)
	}
	delete(errs, "reserve")
	for name, err := range errs {
		require.ErrorIs(t, err, model.ErrNotFound, "%s: another organization inside a tenant transaction", name)
	}
	v.done.Store(true)
	_, err := v.GetCredential(t.Context(), f.org, f.cred.ID)
	require.ErrorIs(t, err, model.ErrInvalid, "a finished transaction")
}

func TestOfflineCallsAreUnavailable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	errs := calls(t.Context(), offlineStore(t).Stores(), &f)
	for name, err := range errs {
		require.ErrorIs(t, err, model.ErrUnavailable, name)
	}
}

func TestRowConversions(t *testing.T) {
	t.Parallel()
	id, org, dom := uuid.New(), uuid.New(), uuid.New()
	local := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.FixedZone("x", 7200))
	c := toCredential(&storedb.Credential{
		ID: id, OrgID: org, Kind: "live", Scopes: []string{"send:tx"}, DomainID: &dom,
		AllowedFrom: nullString("a@b.c"), CreatedAt: local, LastUsedAt: &local,
	})
	assert.Equal(t, model.NewCredentialID(model.UUID(id)), c.ID)
	assert.Equal(t, []model.Scope{model.ScopeSendTx}, c.Scopes)
	assert.Equal(t, model.NewDomainID(model.UUID(dom)), c.DomainID)
	assert.Equal(t, "a@b.c", c.AllowedFrom)
	assert.Equal(t, time.UTC, c.CreatedAt.Location())
	assert.True(t, c.RevokedAt.IsZero())
	assert.Nil(t, toCredential(&storedb.Credential{}).Scopes)

	d := toDomain(&storedb.Domain{ID: id, OrgID: org, Status: "active", CreatedAt: local, VerifiedAt: &local})
	assert.Equal(t, model.DomainActive, d.Status)
	assert.True(t, local.Equal(d.VerifiedAt))

	s := toSuppression(id, nil, "a@b.c", "manual", "all", nil, local)
	assert.Empty(t, s.OrgID)
	assert.Equal(t, model.StreamAll, s.Stream)

	code := int64(550)
	e := toEvent(&storedb.ListMessageEventsRow{ID: id, OrgID: org, MessageID: dom, EventType: "bounced", SmtpCode: &code, OccurredAt: local})
	assert.Equal(t, 550, e.SMTPCode)
	assert.Equal(t, model.NewMessageID(model.UUID(dom)), e.MessageID)

	hash := model.RequestHash{9, 8, 7}
	rec := toIdempotencyRecord(&storedb.IdempotencyKey{
		OrgID: org, Operation: "Op", IdemKey: "k", RequestHash: hash[:],
		State: "completed", ResourceID: nullString("msg_x"), CreatedAt: local, ExpiresAt: local,
	})
	assert.Equal(t, hash, rec.RequestHash)
	assert.Equal(t, "msg_x", rec.ResourceID)
	assert.Equal(t, model.IdempotencyCompleted, rec.State)
}

func TestLogResults(t *testing.T) {
	t.Parallel()
	var n atomic.Int64
	logger := slog.New(countingHandler{n: &n, Handler: slog.DiscardHandler})
	logResults(t.Context(), logger, "up", []*goose.MigrationResult{
		nil, {}, {Source: &goose.Source{Version: 1}, Duration: time.Second},
	})
	assert.Equal(t, int64(1), n.Load())
}

type countingHandler struct {
	slog.Handler
	n *atomic.Int64
}

func (countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h countingHandler) Handle(context.Context, slog.Record) error {
	h.n.Add(1)
	return nil
}
