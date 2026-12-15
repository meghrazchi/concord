package campaign_test

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/campaign"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/schedule"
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

// recordingSender stands in for the send path: like message.Service it
// accepts a message once per idempotency key, and the test can make it
// suppress, refuse or fail chosen sends.
type recordingSender struct {
	mu         sync.Mutex
	accepted   map[string]message.SendRequest // idempotency key -> request
	principals []model.Principal
	calls      int
	// before runs at the start of each call with its number and request.
	before func(call int, req *message.SendRequest) error
	// suppressed lists the addresses the send path answers "suppressed" for.
	suppressed map[string]bool
}

func newRecordingSender() *recordingSender {
	return &recordingSender{accepted: map[string]message.SendRequest{}, suppressed: map[string]bool{}}
}

func (r *recordingSender) SendScheduled(_ context.Context, principal model.Principal, req *message.SendRequest) (message.Result, error) {
	r.mu.Lock()
	r.calls++
	call := r.calls
	r.principals = append(r.principals, principal)
	before := r.before
	r.mu.Unlock()
	if before != nil {
		if err := before(call, req); err != nil {
			return message.Result{}, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !principal.HasScope(model.StreamScope(req.Stream)) {
		return message.Result{}, model.ErrPermissionDenied
	}
	to := req.To[0]
	if r.suppressed[to] {
		return message.Result{Recipients: []message.RecipientResult{{Email: to, Status: model.RecipientSuppressed, Reason: reason.Suppressed}}}, nil
	}
	r.accepted[req.IdempotencyKey] = *req
	id := model.NewMessageID(model.UUID{15: byte(len(r.accepted))})
	return message.Result{MessageID: id, Recipients: []message.RecipientResult{{Email: to, Status: model.RecipientQueued}}}, nil
}

func (r *recordingSender) acceptedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.accepted)
}

func (r *recordingSender) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// fakeTemplates knows which marketing templates are published.
type fakeTemplates struct{ published map[string]bool }

func (f *fakeTemplates) CheckPublished(_ context.Context, _ model.OrgID, stream model.Stream, slug string) error {
	if stream != model.StreamMarketing {
		return model.Reject(reason.TemplateInvalid, "wrong stream")
	}
	if !f.published[slug] {
		return model.Reject(reason.TemplateNotFound, "the template was not found")
	}
	return nil
}

type fixture struct {
	t         *testing.T
	store     *memory.Store
	clock     *clock.Manual
	sender    *recordingSender
	templates *fakeTemplates
	schedules *schedule.Service
	svc       *campaign.Service
	audience  model.Audience
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := t.Context()
	store := memory.New()
	clk := clock.NewManual(start)
	orgs := []model.Organization{
		{ID: orgA, Slug: "acme", Name: "Acme", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: start},
		{ID: orgB, Slug: "globex", Name: "Globex", TrustTier: model.TrustVerified, DailySendQuota: 1000, CreatedAt: start},
	}
	for i := range orgs {
		require.NoError(t, store.CreateOrganization(ctx, orgs[i]))
	}
	domains := []model.Domain{
		{ID: domainA, OrgID: orgA, Name: "acme.com", Status: model.DomainActive, CreatedAt: start},
		{ID: domainP, OrgID: orgA, Name: "pending.acme.io", Status: model.DomainPending, CreatedAt: start},
		{ID: domainB, OrgID: orgB, Name: "globex.com", Status: model.DomainActive, CreatedAt: start},
	}
	for i := range domains {
		require.NoError(t, store.CreateDomain(ctx, domains[i].OrgID, domains[i]))
	}
	ids := idgen.New(clk)
	recorder := audit.NewRecorder(ids, clk)
	env := &fixture{
		t: t, store: store, clock: clk, sender: newRecordingSender(), templates: &fakeTemplates{published: map[string]bool{"spring-sale": true}},
	}
	var err error
	env.schedules, err = schedule.New(schedule.Deps{
		Schedules: store, Domains: store, Tx: store, Idempotency: store, Sender: env.sender,
		IDs: ids, Clock: clk, Audit: recorder, Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	env.svc, err = campaign.New(campaign.Deps{
		Campaigns: store, Contacts: store, Schedules: store, Domains: store, Tx: store, Idempotency: store, Sender: env.sender,
		Templates: env.templates, Scheduler: env.schedules, IDs: ids, Clock: clk, Audit: recorder, Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	env.schedules.SetCampaignRunner(env.svc)
	env.audience = env.newAudience(orgA, "everyone", model.AudienceStatic, nil)
	return env
}

func (env *fixture) newAudience(org model.OrgID, name string, kind model.AudienceKind, filter *model.SegmentFilter) model.Audience {
	env.t.Helper()
	ids := idgen.New(env.clock)
	id, err := ids.NewUUID()
	require.NoError(env.t, err)
	audience := model.Audience{ID: model.NewAudienceID(id), OrgID: org, Name: name, Kind: kind, Filter: filter, CreatedAt: start, UpdatedAt: start}
	require.NoError(env.t, env.store.CreateAudience(env.t.Context(), org, audience))
	return audience
}

// addContacts stores n contacts with status and adds them to the audience;
// the addresses are <prefix><i>@example.com.
func (env *fixture) addContacts(audience model.Audience, prefix string, n int, status model.ContactStatus) {
	env.t.Helper()
	ids := idgen.New(env.clock)
	upserts := make([]model.ContactUpsert, n)
	for i := range n {
		id, err := ids.NewUUID()
		require.NoError(env.t, err)
		upserts[i] = model.ContactUpsert{
			ID: model.NewContactID(id), Email: fmt.Sprintf("%s%d@example.com", prefix, i), Attributes: map[string]any{"first_name": fmt.Sprintf("Name%d", i), "offer": "personal"},
			Status: status, Consent: model.Consent{Source: "signup_form", At: start.Add(-time.Hour)}, At: start,
		}
		env.clock.Advance(time.Millisecond) // distinct creation times keep the listing order stable
	}
	var stored []model.Contact
	for lo := 0; lo < n; lo += model.MaxContactBatch {
		results, err := env.store.UpsertContacts(env.t.Context(), orgA, upserts[lo:min(lo+model.MaxContactBatch, n)])
		require.NoError(env.t, err)
		for i := range results {
			stored = append(stored, results[i].Contact)
		}
	}
	if audience.Kind == model.AudienceStatic {
		for lo := 0; lo < len(stored); lo += model.MaxAudienceMembersPerCall {
			batch := make([]model.ContactID, 0, model.MaxAudienceMembersPerCall)
			chunk := stored[lo:min(lo+model.MaxAudienceMembersPerCall, len(stored))]
			for i := range chunk {
				batch = append(batch, chunk[i].ID)
			}
			_, err := env.store.AddAudienceMembers(env.t.Context(), orgA, audience.ID, batch, start)
			require.NoError(env.t, err)
		}
	}
}

func marketer(org model.OrgID, scopes ...model.Scope) model.Principal {
	if len(scopes) == 0 {
		scopes = []model.Scope{model.ScopeCampaignWrite, model.ScopeCampaignRead, model.ScopeSendMkt}
	}
	return model.Principal{OrgID: org, CredentialID: "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Kind: model.CredentialLive, Scopes: scopes}
}

func (env *fixture) input() campaign.CreateInput {
	return campaign.CreateInput{
		Name: "Spring sale", DomainID: string(domainA), AudienceID: string(env.audience.ID), TemplateSlug: "spring-sale",
		From: "Acme <news@acme.com>", Variables: map[string]any{"offer": "20% off", "shop": "acme"},
	}
}

func (env *fixture) draft() model.Campaign {
	env.t.Helper()
	created, err := env.svc.Create(env.t.Context(), marketer(orgA), env.input())
	require.NoError(env.t, err)
	return created
}

// scheduled stores a draft and schedules it for now.
func (env *fixture) scheduled() model.Campaign {
	env.t.Helper()
	scheduled, err := env.svc.Schedule(env.t.Context(), marketer(orgA), string(env.draft().ID), time.Time{})
	require.NoError(env.t, err)
	return scheduled
}

// runOnce claims the due schedule and executes it as concord-scheduler does.
func (env *fixture) runOnce() (schedule.RunResult, error) {
	env.t.Helper()
	claims, err := env.schedules.ClaimDue(env.t.Context(), 10)
	require.NoError(env.t, err)
	require.Len(env.t, claims, 1)
	return env.schedules.Execute(env.t.Context(), claims[0].OrgID, string(claims[0].ID), claims[0].Epoch)
}

func (env *fixture) reload(id model.CampaignID) model.Campaign {
	env.t.Helper()
	found, err := env.store.GetCampaign(env.t.Context(), orgA, id)
	require.NoError(env.t, err)
	return found
}
