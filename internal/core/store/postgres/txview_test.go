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
	fixture := fixture{org: org, now: now}
	fixture.cred = model.Credential{
		ID: model.NewCredentialID(uuid7(t)), OrgID: org, KeyID: "k", Kind: model.CredentialLive,
		Scopes: []model.Scope{model.ScopeSendTx}, DomainID: model.NewDomainID(uuid7(t)), CreatedAt: now,
	}
	fixture.dom = model.Domain{ID: model.NewDomainID(uuid7(t)), OrgID: org, Name: "d.example", CreatedAt: now}
	fixture.msg = model.Message{
		ID: model.NewMessageID(uuid7(t)), OrgID: org, Stream: model.StreamTransactional, CreatedAt: now,
		DomainID: fixture.dom.ID, CredentialID: fixture.cred.ID, Tags: []string{"t"},
		Recipients: []model.Recipient{{Email: "a@example.org", Type: model.RecipientTo}},
	}
	fixture.sup = model.Suppression{ID: model.NewSuppressionID(uuid7(t)), OrgID: org, Email: "a@example.org", Reason: model.SuppressManual, CreatedAt: now}
	fixture.key = model.DKIMKey{
		OrgID: org, DomainID: fixture.dom.ID, Selector: "s", Algorithm: model.DKIMRSASHA256,
		PublicKey: []byte{1}, PrivateKeySealed: []byte{1}, Status: model.DKIMKeyActive, CreatedAt: now,
	}
	fixture.event = model.Event{ID: model.NewEventID(uuid7(t)), OrgID: org, MessageID: fixture.msg.ID, Type: model.EventSent, SMTPCode: 250, OccurredAt: now}
	fixture.audit = model.AuditEvent{ID: model.NewAuditEventID(uuid7(t)), OrgID: org, ActorType: model.ActorSystem, OccurredAt: now}
	fixture.entry = model.OutboxEntry{OrgID: org, MessageID: fixture.msg.ID, Stream: model.StreamTransactional, CreatedAt: now}
	fixture.res = model.IdempotencyRecord{OrgID: org, Operation: "Op", Key: "k", CreatedAt: now}
	fixture.hook = model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(uuid7(t)), OrgID: org, URL: "https://h.example/x",
		Events: []model.WebhookEventType{model.WebhookEmailSent}, SecretSealed: []byte{1}, Active: true, CreatedAt: now,
	}
	fixture.whd = model.WebhookDelivery{
		ID: model.NewWebhookDeliveryID(uuid7(t)), OrgID: org, EndpointID: fixture.hook.ID, EventID: fixture.event.ID,
		EventType: model.WebhookEmailSent, Payload: []byte(`{}`), Status: model.WebhookPending, CreatedAt: now, NextRetryAt: now,
	}
	fixture.dnc = model.DNSConnection{
		ID: model.NewDNSConnectionID(uuid7(t)), OrgID: org, DomainID: fixture.dom.ID, Provider: "cloudflare", Zone: "d.example",
		CredentialsSealed: []byte{1}, Status: model.DNSConnectionActive, CreatedAt: now,
	}
	return fixture
}

// txView returns a transaction view of org over a fake transaction.
func txView(t *testing.T, org model.OrgID, tx *fakeTx) ports.Stores {
	t.Helper()
	v := &view{s: offlineStore(t), tx: tx, tenant: org, done: new(atomic.Bool)}
	return v.stores()
}

// calls runs every port method once and returns the errors by name.
func calls(ctx context.Context, stores ports.Stores, fixture *fixture) map[string]error {
	errs := map[string]error{}
	_, errs["get org"] = stores.Organizations.GetOrganization(ctx, fixture.org)
	errs["create cred"] = stores.Credentials.CreateCredential(ctx, fixture.org, fixture.cred)
	_, errs["get cred"] = stores.Credentials.GetCredential(ctx, fixture.org, fixture.cred.ID)
	_, errs["key lookup"] = stores.Credentials.GetCredentialByKeyID(ctx, "k")
	_, errs["revoke"] = stores.Credentials.RevokeCredential(ctx, fixture.org, fixture.cred.ID, fixture.now)
	errs["touch"] = stores.Credentials.TouchCredential(ctx, fixture.org, fixture.cred.ID, fixture.now)
	_, errs["list creds"] = stores.Credentials.ListCredentials(ctx, fixture.org, true, model.PageRequest{})
	errs["create domain"] = stores.Domains.CreateDomain(ctx, fixture.org, fixture.dom)
	_, errs["get domain"] = stores.Domains.GetDomain(ctx, fixture.org, fixture.dom.ID)
	_, errs["get domain by name"] = stores.Domains.GetDomainByName(ctx, fixture.org, fixture.dom.Name)
	_, errs["list domains"] = stores.Domains.ListDomains(ctx, fixture.org, model.PageRequest{})
	_, errs["update domain"] = stores.Domains.UpdateDomainStatus(ctx, fixture.org, fixture.dom.ID, model.DomainActive, fixture.now)
	errs["put checks"] = stores.Domains.PutDNSChecks(ctx, fixture.org, fixture.dom.ID, []model.DNSCheck{{Status: model.DNSCheckVerified, CheckedAt: fixture.now}})
	_, errs["list checks"] = stores.Domains.ListDNSChecks(ctx, fixture.org, fixture.dom.ID)
	errs["put dkim"] = stores.Domains.PutDKIMKey(ctx, fixture.org, fixture.key)
	_, errs["list dkim"] = stores.Domains.ListDKIMKeys(ctx, fixture.org, fixture.dom.ID)
	_, errs["claim domains"] = stores.Domains.ClaimDomainChecks(ctx, fixture.now, time.Minute, fixture.now, 5)
	errs["schedule check"] = stores.Domains.ScheduleDomainCheck(ctx, fixture.org, fixture.dom.ID,
		model.DomainCheckSchedule{Claim: fixture.now, CheckedAt: fixture.now, NextCheckAt: fixture.now})
	errs["add sup"] = stores.Suppressions.AddSuppression(ctx, fixture.org, fixture.sup)
	_, errs["find sup"] = stores.Suppressions.FindSuppression(ctx, fixture.org, fixture.sup.Email, model.StreamAll)
	_, errs["find sups"] = stores.Suppressions.FindSuppressions(ctx, fixture.org, []string{fixture.sup.Email}, model.StreamAll)
	errs["remove sup"] = stores.Suppressions.RemoveSuppression(ctx, fixture.org, fixture.sup.Email, model.StreamAll)
	_, errs["list sups"] = stores.Suppressions.ListSuppressions(ctx, fixture.org, model.SuppressionFilter{}, model.PageRequest{})
	global := fixture.sup
	global.OrgID = ""
	errs["add global"] = stores.Suppressions.AddGlobalSuppression(ctx, global)
	errs["remove global"] = stores.Suppressions.RemoveGlobalSuppression(ctx, global.Email)
	errs["create msg"] = stores.Messages.CreateMessage(ctx, fixture.org, fixture.msg)
	_, errs["get msg"] = stores.Messages.GetMessage(ctx, fixture.org, fixture.msg.ID)
	errs["append"] = stores.Messages.AppendEvents(ctx, fixture.org, []model.Event{fixture.event})
	_, errs["list events"] = stores.Messages.ListMessageEvents(ctx, fixture.org, fixture.msg.ID, model.PageRequest{})
	_, _, errs["reserve"] = stores.Idempotency.Reserve(ctx, fixture.org, "Op", "k", model.RequestHash{}, fixture.now, time.Minute)
	errs["complete"] = stores.Idempotency.Complete(ctx, fixture.org, fixture.res, "r", nil, fixture.now, time.Hour)
	errs["release"] = stores.Idempotency.Release(ctx, fixture.org, fixture.res)
	errs["append audit"] = stores.Audit.AppendAudit(ctx, fixture.org, fixture.audit)
	_, errs["list audit"] = stores.Audit.ListAudit(ctx, fixture.org, model.AuditFilter{}, model.PageRequest{})
	errs["enqueue"] = stores.Outbox.Enqueue(ctx, fixture.org, fixture.entry)
	_, errs["claim"] = stores.Outbox.Claim(ctx, fixture.now, time.Minute, 5)
	errs["ack"] = stores.Outbox.Ack(ctx, fixture.org, fixture.msg.ID)
	errs["create org"] = stores.Organizations.CreateOrganization(ctx, model.Organization{ID: fixture.org, Slug: "s", CreatedAt: fixture.now})
	webhookCalls(ctx, stores, fixture, errs)
	dnsConnectionCalls(ctx, stores, fixture, errs)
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
	fixture := newFixture(t)
	boom := errors.New("boom")

	tx := newFakeTx()
	tx.execErr = boom
	st := txView(t, fixture.org, tx)
	require.ErrorIs(t, st.Credentials.CreateCredential(t.Context(), fixture.org, fixture.cred), boom)
	require.ErrorIs(t, st.Messages.CreateMessage(t.Context(), fixture.org, fixture.msg), boom)
	assert.Equal(t, int64(2), tx.rollback.Load(), "failed writes roll back to their savepoint")

	tx = newFakeTx()
	tx.beginErr = boom
	require.ErrorIs(t, txView(t, fixture.org, tx).Credentials.CreateCredential(t.Context(), fixture.org, fixture.cred), boom)
}

func TestTransactionViewScope(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	other := newFixture(t)
	v := &view{s: offlineStore(t), tx: newFakeTx(), tenant: fixture.org, done: new(atomic.Bool)}
	errs := calls(t.Context(), v.stores(), &other)
	for _, name := range []string{"key lookup", "claim", "claim deliveries", "claim domains"} { // platform calls see only the tenant (SQL side)
		delete(errs, name)
	}
	delete(errs, "reserve")
	for name, err := range errs {
		require.ErrorIs(t, err, model.ErrNotFound, "%s: another organization inside a tenant transaction", name)
	}
	v.done.Store(true)
	_, err := v.GetCredential(t.Context(), fixture.org, fixture.cred.ID)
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
