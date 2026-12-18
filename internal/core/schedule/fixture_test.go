package schedule_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/schedule"
	lockmemory "github.com/meghrazchi/concord/internal/core/schedulelock/memory"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	orgA    model.OrgID    = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	orgB    model.OrgID    = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	domainA model.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	domainP model.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2P"
	domainB model.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
)

var start = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// recordingSender stands in for the send path: it accepts a message once per
// idempotency key, like message.Service does, and can be told to fail.
type recordingSender struct {
	mu       sync.Mutex
	accepted map[string]string // idempotency key -> recipient
	requests []message.SendRequest
	calls    int
	failWith func(call int, to string) error
}

func newRecordingSender() *recordingSender {
	return &recordingSender{accepted: map[string]string{}}
}

func (r *recordingSender) SendScheduled(_ context.Context, principal model.Principal, req *message.SendRequest) (message.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.requests = append(r.requests, *req)
	if principal.Kind != model.CredentialScheduler || !principal.HasScope(model.ScopeSendTx) {
		return message.Result{}, model.ErrPermissionDenied
	}
	if r.failWith != nil {
		if err := r.failWith(r.calls, req.To[0]); err != nil {
			return message.Result{}, err
		}
	}
	r.accepted[req.IdempotencyKey] = req.To[0]
	return message.Result{Recipients: []message.RecipientResult{{Email: req.To[0], Status: model.RecipientQueued}}}, nil
}

// recipients returns the addresses that were accepted, sorted by key.
func (r *recordingSender) recipients() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.accepted))
	for _, to := range r.accepted {
		out = append(out, to)
	}
	return out
}

func (r *recordingSender) acceptedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.accepted)
}

type fixture struct {
	t      *testing.T
	store  *memory.Store
	clock  *clock.Manual
	sender *recordingSender
	locker *lockmemory.Locker
	svc    *schedule.Service
}

func newFixture(t *testing.T, mutate ...func(*schedule.Deps)) *fixture {
	t.Helper()
	store := memory.New()
	clk := clock.NewManual(start)
	orgs := []model.Organization{
		{ID: orgA, Slug: "acme", Name: "Acme", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: start},
		{ID: orgB, Slug: "globex", Name: "Globex", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: start},
	}
	for i := range orgs {
		require.NoError(t, store.CreateOrganization(t.Context(), orgs[i]))
	}
	domains := []model.Domain{
		{ID: domainA, OrgID: orgA, Name: "acme.com", Status: model.DomainActive, CreatedAt: start},
		{ID: domainP, OrgID: orgA, Name: "pending.acme.io", Status: model.DomainPending, CreatedAt: start},
		{ID: domainB, OrgID: orgB, Name: "globex.com", Status: model.DomainActive, CreatedAt: start},
	}
	for i := range domains {
		require.NoError(t, store.CreateDomain(t.Context(), domains[i].OrgID, domains[i]))
	}
	ids := idgen.New(clk)
	env := &fixture{t: t, store: store, clock: clk, sender: newRecordingSender(), locker: lockmemory.New(clk)}
	deps := schedule.Deps{
		Schedules: store, Domains: store, Tx: store, Idempotency: store, Sender: env.sender, Locker: env.locker,
		IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Logger: slog.New(slog.DiscardHandler),
	}
	for _, change := range mutate {
		change(&deps)
	}
	svc, err := schedule.New(deps)
	require.NoError(t, err)
	env.svc = svc
	return env
}

func principalOf(org model.OrgID, scopes ...model.Scope) model.Principal {
	if len(scopes) == 0 {
		scopes = []model.Scope{model.ScopeSendTx, model.ScopeSendRead}
	}
	return model.Principal{OrgID: org, CredentialID: "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Kind: model.CredentialLive, Scopes: scopes}
}

func ownerA() model.Principal { return principalOf(orgA) }

func payloadTo(addresses ...string) model.SchedulePayload {
	recipients := make([]model.ScheduleRecipient, len(addresses))
	for i, address := range addresses {
		recipients[i] = model.ScheduleRecipient{Email: address}
	}
	return model.SchedulePayload{From: "Acme <news@acme.com>", Recipients: recipients, Subject: "Hello", Text: "Hi there"}
}

func (env *fixture) createOneOff(runAt time.Time, addresses ...string) model.Schedule {
	env.t.Helper()
	created, err := env.svc.Create(env.t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: runAt, Payload: payloadTo(addresses...),
	})
	require.NoError(env.t, err)
	return created
}

// claimOne claims the single due schedule.
func (env *fixture) claimOne() model.ScheduleClaim {
	env.t.Helper()
	claims, err := env.svc.ClaimDue(env.t.Context(), 10)
	require.NoError(env.t, err)
	require.Len(env.t, claims, 1)
	return claims[0]
}

// fakeTemplates stands in for the template service: it knows which slugs of
// which organization are published.
type fakeTemplates struct {
	published map[model.OrgID]map[string]bool
	checked   int
}

// newFakeTemplates publishes the template "receipt" for org.
func newFakeTemplates(org model.OrgID) *fakeTemplates {
	return &fakeTemplates{published: map[model.OrgID]map[string]bool{org: {"receipt": true}}}
}

func (f *fakeTemplates) CheckSendable(_ context.Context, org model.OrgID, stream model.Stream, slug string, _ map[string]any) error {
	f.checked++
	if stream != model.StreamTransactional {
		return model.Reject(reason.TemplateInvalid, "wrong stream")
	}
	if !f.published[org][slug] {
		return model.Reject(reason.TemplateNotFound, "the template was not found")
	}
	return nil
}

func withTemplates(templates schedule.TemplateChecker) func(*schedule.Deps) {
	return func(deps *schedule.Deps) { deps.Templates = templates }
}

func templatePayloadTo(addresses ...string) model.SchedulePayload {
	payload := payloadTo(addresses...)
	payload.Subject, payload.Text = "", ""
	payload.TemplateSlug, payload.Variables = "receipt", map[string]any{"order_id": "1042"}
	return payload
}
