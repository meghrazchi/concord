package campaign_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/campaign"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestCreateStoresADraftThatSendsNothing(t *testing.T) {
	t.Parallel()
	env := newFixture(t)

	created, err := env.svc.Create(t.Context(), marketer(orgA), env.input())

	require.NoError(t, err)
	assert.Equal(t, model.CampaignDraft, created.Status)
	assert.Equal(t, "spring-sale", created.TemplateSlug)
	assert.Equal(t, env.audience.ID, created.AudienceID)
	assert.Equal(t, model.CampaignCounts{}, created.Counts)
	assert.Empty(t, created.ScheduleID)
	assert.Zero(t, env.sender.callCount())
}

func TestCreateRules(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		principal model.Principal
		change    func(*campaign.CreateInput)
		wantErr   error
		wantCode  reason.Reason
	}{
		"campaign:draft is enough for an agent": {principal: marketer(orgA, model.ScopeCampaignDraft)},
		"no scope":                              {principal: marketer(orgA, model.ScopeContactRead), wantErr: model.ErrPermissionDenied},
		"no organization":                       {principal: marketer(""), wantErr: model.ErrUnauthenticated},
		"read scope cannot write":               {principal: marketer(orgA, model.ScopeCampaignRead), wantErr: model.ErrPermissionDenied},
		"blank name":                            {principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.Name = " " }, wantErr: model.ErrInvalid},
		"domain not verified": {
			principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.DomainID, in.From = string(domainP), "x@pending.acme.io" }, wantCode: reason.DomainNotVerified,
		},
		"sender outside the domain": {principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.From = "x@other.example" }, wantCode: reason.DomainNotAligned},
		"domain of another organization": {
			principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.DomainID, in.From = string(domainB), "x@globex.com" }, wantErr: model.ErrNotFound,
		},
		"audience that does not exist": {
			principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.AudienceID = "aun_01JE5Z3W3Q8V7K2N4M6P8R0T2Z" }, wantErr: model.ErrNotFound,
		},
		"malformed audience":     {principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.AudienceID = "nope" }, wantErr: model.ErrInvalid},
		"template not published": {principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.TemplateSlug = "draft-only" }, wantCode: reason.TemplateNotFound},
		"missing template":       {principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.TemplateSlug = "" }, wantErr: model.ErrInvalid},
		"oversized variables":    {principal: marketer(orgA), change: func(in *campaign.CreateInput) { in.Variables = map[string]any{"x": string(make([]byte, 20<<10))} }, wantErr: model.ErrInvalid},
		"credential bound to another domain": {
			principal: model.Principal{OrgID: orgA, Scopes: []model.Scope{model.ScopeCampaignWrite}, DomainID: domainP}, wantErr: model.ErrPermissionDenied,
		},
		"credential limited to one sender": {
			principal: model.Principal{OrgID: orgA, Scopes: []model.Scope{model.ScopeCampaignWrite}, AllowedFrom: "only@acme.com"}, wantCode: reason.DomainNotAligned,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t)
			in := env.input()
			if test.change != nil {
				test.change(&in)
			}

			_, err := env.svc.Create(t.Context(), test.principal, in)

			switch {
			case test.wantErr != nil:
				require.ErrorIs(t, err, test.wantErr)
			case test.wantCode != "":
				var rejection *model.RejectionError
				require.ErrorAs(t, err, &rejection)
				assert.Equal(t, test.wantCode, rejection.Reason)
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestCreateWithAnIdempotencyKey(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := env.input()
	in.IdempotencyKey = "create-1"

	first, err := env.svc.Create(t.Context(), marketer(orgA), in)
	require.NoError(t, err)
	replay, err := env.svc.Create(t.Context(), marketer(orgA), in)
	require.NoError(t, err)
	assert.Equal(t, first.ID, replay.ID, "a retry returns the campaign it created")

	in.Name = "Another name"
	_, err = env.svc.Create(t.Context(), marketer(orgA), in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)

	page, err := env.svc.List(t.Context(), marketer(orgA), model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
}

func TestUpdateEditsOnlyADraft(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	draft := env.draft()

	updated, err := env.svc.Update(t.Context(), marketer(orgA, model.ScopeCampaignDraft), campaign.UpdateInput{ID: string(draft.ID), Name: "Summer sale"})
	require.NoError(t, err)
	assert.Equal(t, "Summer sale", updated.Name)
	assert.Equal(t, draft.TemplateSlug, updated.TemplateSlug, "a field left empty keeps its value")
	assert.Equal(t, draft.Variables, updated.Variables)

	cleared, err := env.svc.Update(t.Context(), marketer(orgA), campaign.UpdateInput{ID: string(draft.ID), Variables: map[string]any{}})
	require.NoError(t, err)
	assert.Empty(t, cleared.Variables, "an empty object clears the variables")

	_, err = env.svc.Update(t.Context(), marketer(orgA), campaign.UpdateInput{ID: string(draft.ID), TemplateSlug: "unknown"})
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)

	_, err = env.svc.Schedule(t.Context(), marketer(orgA), string(draft.ID), start.Add(time.Hour))
	require.NoError(t, err)
	_, err = env.svc.Update(t.Context(), marketer(orgA), campaign.UpdateInput{ID: string(draft.ID), Name: "Too late"})
	require.ErrorIs(t, err, model.ErrCampaignState)

	_, err = env.svc.Update(t.Context(), marketer(orgB), campaign.UpdateInput{ID: string(draft.ID), Name: "Not yours"})
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestReadsAreScopedToTheOrganization(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	draft := env.draft()

	got, err := env.svc.Get(t.Context(), marketer(orgA), string(draft.ID))
	require.NoError(t, err)
	assert.Equal(t, draft.ID, got.ID)
	_, err = env.svc.Get(t.Context(), marketer(orgB), string(draft.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.Get(t.Context(), marketer(orgA, model.ScopeCampaignWrite), string(draft.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied, "reading needs campaign:read")
	_, err = env.svc.Get(t.Context(), marketer(orgA), "nope")
	require.ErrorIs(t, err, model.ErrInvalid)

	other, err := env.svc.List(t.Context(), marketer(orgB), model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, other.Items)
	_, err = env.svc.List(t.Context(), marketer(orgA, model.ScopeCampaignDraft), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}
