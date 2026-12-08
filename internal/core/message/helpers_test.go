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

var t0 = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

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
	f := &fixture{store: memory.New(), blobs: blobmemory.New(), clock: clock.NewManual(t0), scanner: noop.New()}
	ctx := t.Context()
	for _, o := range []model.Organization{
		{ID: orgA, Slug: "acme", Name: "Acme", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: t0},
		{ID: orgB, Slug: "globex", Name: "Globex", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: t0},
	} {
		require.NoError(t, f.store.CreateOrganization(ctx, o))
	}
	domains := []model.Domain{
		{ID: domA, OrgID: orgA, Name: "acme.com", Status: model.DomainActive, CreatedAt: t0},
		{ID: domP, OrgID: orgA, Name: "pending.acme.io", Status: model.DomainPending, CreatedAt: t0},
		{ID: domB, OrgID: orgB, Name: "globex.com", Status: model.DomainActive, CreatedAt: t0},
	}
	for i := range domains {
		require.NoError(t, f.store.CreateDomain(ctx, domains[i].OrgID, domains[i]))
	}
	for _, o := range opts {
		o(f)
	}
	if f.eval == nil {
		en, err := policy.New(policy.Deps{
			Organizations: f.store, Domains: f.store, Suppressions: f.store,
			Limiter: ratememory.New(f.clock), Scanner: f.scanner,
			Reputation: policytest.Reputation{}, Warmup: policytest.Warmup{},
		}, f.policy, f.clock)
		require.NoError(t, err)
		f.eval = en
	}
	d := message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: f.store, Idempotency: f.store, Transactor: f.store,
		Blobs: f.blobs, Policy: f.eval, IDs: idgen.NewWithReader(f.clock, &counterReader{}), Clock: f.clock,
		Logger: slog.New(slog.DiscardHandler), MaxMessageBytes: maxMsg, Notify: func() { f.notified.Add(1) },
	}
	for _, m := range f.mods {
		m(&d)
	}
	f.deps = d
	svc, err := message.NewService(f.deps)
	require.NoError(t, err)
	f.svc = svc
	return f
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
	entries, err := f.store.Claim(t.Context(), t0.Add(24*time.Hour), time.Minute, 100)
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
