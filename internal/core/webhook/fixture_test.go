package webhook

import (
	"context"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// publicIP is a documentation-free public address (example.com).
var publicIP = netip.MustParseAddr("93.184.216.34")

const hookHost = "hooks.acme.example"

type fixture struct {
	t        *testing.T
	mem      *memory.Store
	stores   ports.Stores
	clock    *clock.Manual
	ids      *idgen.Generator
	keys     ports.KeyManager
	resolver *static.Resolver
	svc      *Service
	notified atomic.Int64
	orgA     model.OrgID
	orgB     model.OrgID
	adminA   model.Principal
	adminB   model.Principal
}

type opt func(*Deps)

func newFixture(t *testing.T, opts ...opt) *fixture {
	t.Helper()
	memStore := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	keys, err := keysmemory.New(nil)
	require.NoError(t, err)
	resolver := static.New()
	resolver.SetIP(hookHost, publicIP)
	env := &fixture{t: t, mem: memStore, stores: memStore.Stores(), clock: clk, ids: ids, keys: keys, resolver: resolver}
	deps := Deps{
		Webhooks: memStore.Stores().Webhooks, Tx: memStore, Idempotency: memStore.Stores().Idempotency, Keys: keys, Resolver: resolver,
		IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Notify: func() { env.notified.Add(1) },
	}
	for _, option := range opts {
		option(&deps)
	}
	svc, err := New(deps)
	require.NoError(t, err)
	env.svc = svc
	env.orgA, env.orgB = env.newOrg("acme"), env.newOrg("globex")
	env.adminA = model.Principal{OrgID: env.orgA, CredentialID: "key_a", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	env.adminB = model.Principal{OrgID: env.orgB, CredentialID: "key_b", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	return env
}

func (f *fixture) newOrg(slug string) model.OrgID {
	u, err := f.ids.NewUUID()
	require.NoError(f.t, err)
	id := model.NewOrgID(u)
	require.NoError(f.t, f.stores.Organizations.CreateOrganization(f.t.Context(), model.Organization{
		ID: id, Slug: slug, Name: slug, TrustTier: model.TrustProbation, CreatedAt: epoch,
	}))
	return id
}

var keySeq atomic.Int64

func idemKey() string { return "idem-" + time.Unix(keySeq.Add(1), 0).UTC().Format("150405") }

// endpoint creates an endpoint for p subscribed to events.
func (f *fixture) endpoint(p model.Principal, events ...string) Created {
	f.t.Helper()
	if len(events) == 0 {
		events = []string{string(model.WebhookEmailDelivered)}
	}
	c, err := f.svc.Create(f.t.Context(), p, CreateInput{URL: "https://" + hookHost + "/concord", Events: events, IdempotencyKey: idemKey()})
	require.NoError(f.t, err)
	return c
}

func (f *fixture) newID() model.UUID {
	u, err := f.ids.NewUUID()
	require.NoError(f.t, err)
	return u
}

// message stores a message in org and returns it.
func (f *fixture) message(org model.OrgID) model.Message {
	f.t.Helper()
	m := model.Message{
		ID: model.NewMessageID(f.newID()), OrgID: org, DomainID: model.NewDomainID(f.newID()),
		CredentialID: model.NewCredentialID(f.newID()), Stream: model.StreamTransactional, Source: model.SourceREST,
		IdempotencyKey: idemKey(), From: "billing@acme.example", SubjectSHA256: []byte{1},
		Recipients: []model.Recipient{{Email: "ana@example.org", Type: model.RecipientTo, Status: model.RecipientQueued}},
		SizeBytes:  10, BlobKey: "mime/raw.eml", CreatedAt: f.clock.Now(),
	}
	require.NoError(f.t, f.stores.Messages.CreateMessage(f.t.Context(), org, m))
	return m
}

func (f *fixture) event(m model.Message, typ model.EventType) model.Event {
	return model.Event{
		ID: model.NewEventID(f.newID()), OrgID: m.OrgID, MessageID: m.ID, Type: typ, Recipient: "ana@example.org",
		SMTPCode: 250, Detail: "2.0.0 OK", OccurredAt: f.clock.Now(),
	}
}

// deliveries returns every delivery of an endpoint.
func (f *fixture) deliveries(org model.OrgID, id model.WebhookEndpointID) []model.WebhookDelivery {
	f.t.Helper()
	page, err := f.stores.Webhooks.ListWebhookDeliveries(f.t.Context(), org, id, model.PageRequest{Size: 100})
	require.NoError(f.t, err)
	return page.Items
}

func (f *fixture) auditActions(org model.OrgID) []string {
	f.t.Helper()
	page, err := f.stores.Audit.ListAudit(f.t.Context(), org, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(f.t, err)
	out := make([]string, 0, len(page.Items))
	for i := range page.Items {
		out = append(out, page.Items[i].Action)
	}
	return out
}

// fakePoster records requests and answers with respond.
type fakePoster struct {
	mu       sync.Mutex
	requests []ports.WebhookRequest
	respond  func(ports.WebhookRequest) (ports.WebhookResponse, error)
}

func (p *fakePoster) Post(ctx context.Context, req ports.WebhookRequest) (ports.WebhookResponse, error) {
	if _, ok := ctx.Deadline(); !ok {
		panic("Post without a deadline")
	}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	respond := p.respond
	p.mu.Unlock()
	if respond == nil {
		return ports.WebhookResponse{StatusCode: 200}, nil
	}
	return respond(req)
}

func (p *fakePoster) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *fakePoster) last() ports.WebhookRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[len(p.requests)-1]
}

func (f *fixture) dispatcher(p *fakePoster, cfg DispatcherConfig) *Dispatcher {
	f.t.Helper()
	d, err := NewDispatcher(DispatcherDeps{
		Webhooks: f.stores.Webhooks, Keys: f.keys, Poster: p, Clock: f.clock, Logger: slog.New(slog.DiscardHandler),
	}, cfg)
	require.NoError(f.t, err)
	return d
}
