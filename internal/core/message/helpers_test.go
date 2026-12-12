package message_test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/policy/policytest"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/scan/noop"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	orgA   model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	orgB   model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	domA   model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	domP   model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2P"
	domB   model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	credA  model.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	credB  model.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	maxMsg                    = 64 << 10
)

var epoch = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

// counterReader yields 0, 1, 2, ... so generated IDs are deterministic.
type counterReader struct {
	mu sync.Mutex
	n  byte
}

func (r *counterReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range p {
		r.n++
		p[i] = r.n
	}
	return len(p), nil
}

type fixture struct {
	store    *memory.Store
	blobs    *blobmemory.Store
	clock    *clock.Manual
	svc      *message.Service
	notified atomic.Int32
	deps     message.Deps
	mods     []func(*message.Deps)
	policy   policy.Config
	eval     message.Evaluator
	scanner  ports.Scanner
}

type option func(*fixture)

func withEvaluator(e message.Evaluator) option { return func(f *fixture) { f.eval = e } }
func withPolicy(c policy.Config) option        { return func(f *fixture) { f.policy = c } }
func withDeps(fn func(*message.Deps)) option {
	return func(f *fixture) { f.mods = append(f.mods, fn) }
}

func newFixture(t *testing.T, opts ...option) *fixture {
	t.Helper()
	created := &fixture{store: memory.New(), blobs: blobmemory.New(), clock: clock.NewManual(epoch), scanner: noop.New()}
	ctx := t.Context()
	orgs := []model.Organization{
		{ID: orgA, Slug: "acme", Name: "Acme", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: epoch},
		{ID: orgB, Slug: "globex", Name: "Globex", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: epoch},
	}
	for i := range orgs {
		require.NoError(t, created.store.CreateOrganization(ctx, orgs[i]))
	}
	domains := []model.Domain{
		{ID: domA, OrgID: orgA, Name: "acme.com", Status: model.DomainActive, CreatedAt: epoch},
		{ID: domP, OrgID: orgA, Name: "pending.acme.io", Status: model.DomainPending, CreatedAt: epoch},
		{ID: domB, OrgID: orgB, Name: "globex.com", Status: model.DomainActive, CreatedAt: epoch},
	}
	for i := range domains {
		require.NoError(t, created.store.CreateDomain(ctx, domains[i].OrgID, domains[i]))
	}
	for _, o := range opts {
		o(created)
	}
	if created.eval == nil {
		en, err := policy.New(policy.Deps{
			Organizations: created.store, Domains: created.store, Suppressions: created.store, Aliases: created.store,
			Limiter: ratememory.New(created.clock), Scanner: created.scanner,
			Reputation: policytest.Reputation{}, Warmup: policytest.Warmup{},
		}, created.policy, created.clock)
		require.NoError(t, err)
		created.eval = en
	}
	d := message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: created.store, Idempotency: created.store, Transactor: created.store,
		Blobs: created.blobs, Policy: created.eval, IDs: idgen.NewWithReader(created.clock, &counterReader{}), Clock: created.clock,
		Logger: slog.New(slog.DiscardHandler), MaxMessageBytes: maxMsg, Notify: func() { created.notified.Add(1) },
	}
	for _, m := range created.mods {
		m(&d)
	}
	created.deps = d
	svc, err := message.NewService(created.deps)
	require.NoError(t, err)
	created.svc = svc
	return created
}

func principal(org model.OrgID, cred model.CredentialID, kind model.CredentialKind, scopes ...model.Scope) model.Principal {
	if len(scopes) == 0 {
		scopes = []model.Scope{model.ScopeSendTx, model.ScopeSendMkt, model.ScopeSendRead}
	}
	return model.Principal{OrgID: org, CredentialID: cred, Kind: kind, Scopes: scopes}
}

func ctxA(t *testing.T) context.Context {
	t.Helper()
	return rpc.WithPrincipal(t.Context(), principal(orgA, credA, model.CredentialLive))
}

func ctxB(t *testing.T) context.Context {
	t.Helper()
	return rpc.WithPrincipal(t.Context(), principal(orgB, credB, model.CredentialLive))
}

func request() *message.SendRequest {
	return &message.SendRequest{
		From: "Acme Billing <billing@acme.com>", To: []string{"ana@example.org"}, Cc: []string{"carl@example.org"},
		Bcc: []string{"audit@example.net"}, Subject: "Your receipt", Text: "Thanks for your order.",
		Tags: []string{"receipt"}, IdempotencyKey: "order-1042",
	}
}

func (f *fixture) blob(t *testing.T, id model.MessageID) string {
	t.Helper()
	rc, err := f.blobs.Get(t.Context(), orgA, message.BlobKey(id))
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(b)
}

func (f *fixture) outbox(t *testing.T) []model.OutboxEntry {
	t.Helper()
	entries, err := f.store.Claim(t.Context(), epoch.Add(24*time.Hour), time.Minute, 100)
	require.NoError(t, err)
	return entries
}

func requireReason(t *testing.T, err error, want reason.Reason) {
	t.Helper()
	require.Error(t, err)
	got, _, ok := reason.FromError(rpc.ToConnect(err))
	require.True(t, ok)
	assert.Equal(t, want, got, "error: %v", err)
}
