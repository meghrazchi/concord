package porttest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func campaignOf(t *testing.T, dom model.Domain, audience model.Audience, n int) model.Campaign {
	t.Helper()
	return model.Campaign{
		ID: model.NewCampaignID(newUUID(t)), OrgID: dom.OrgID, DomainID: dom.ID, AudienceID: audience.ID,
		Name: "Spring sale", TemplateSlug: "spring-sale", From: "News <news@" + dom.Name + ">",
		Variables: map[string]any{"offer": "20%"}, Status: model.CampaignDraft, CreatedAt: at(n), UpdatedAt: at(n),
	}
}

// storedCampaign creates a domain, a static audience and a draft campaign.
func storedCampaign(ctx context.Context, t *testing.T, stores ports.Stores, orgID model.OrgID) (model.Campaign, model.Audience, model.Domain) {
	t.Helper()
	const n = 1
	dom := storedDomain(ctx, t, stores, orgID, n, model.DomainActive)
	audience := audienceInput(t, orgID, n, "everyone")
	require.NoError(t, stores.Contacts.CreateAudience(ctx, orgID, audience))
	campaign := campaignOf(t, dom, audience, n)
	require.NoError(t, stores.Campaigns.CreateCampaign(ctx, orgID, campaign))
	return campaign, audience, dom
}

func recipientOf(t *testing.T, outcome model.CampaignOutcome) model.CampaignRecipient {
	t.Helper()
	return model.CampaignRecipient{ContactID: model.NewContactID(newUUID(t)), Outcome: outcome}
}

// RunCampaignStoreSuite runs the ports.CampaignStore contract.
func RunCampaignStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("CreateGetList", func(t *testing.T) { t.Parallel(); campaignCreateGetList(t, newStores) })
	t.Run("CreateRules", func(t *testing.T) { t.Parallel(); campaignCreateRules(t, newStores) })
	t.Run("TenantIsolation", func(t *testing.T) { t.Parallel(); campaignTenantIsolation(t, newStores) })
	t.Run("UpdateDraft", func(t *testing.T) { t.Parallel(); campaignUpdateDraft(t, newStores) })
	t.Run("Transitions", func(t *testing.T) { t.Parallel(); campaignTransitions(t, newStores) })
	t.Run("RecordBatchIsIdempotent", func(t *testing.T) { t.Parallel(); campaignRecordBatch(t, newStores) })
	t.Run("RecordBatchNeedsFanOut", func(t *testing.T) { t.Parallel(); campaignRecordBatchState(t, newStores) })
	t.Run("AudienceDeleteClearsTheReference", func(t *testing.T) { t.Parallel(); campaignAudienceDelete(t, newStores) })
	t.Run("DomainDeleteCascades", func(t *testing.T) { t.Parallel(); campaignDomainDelete(t, newStores) })
}

func campaignCreateGetList(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	first, audience, dom := storedCampaign(ctx, t, stores, org.ID)
	second := campaignOf(t, dom, audience, 2)
	require.NoError(t, stores.Campaigns.CreateCampaign(ctx, org.ID, second))

	got, err := stores.Campaigns.GetCampaign(ctx, org.ID, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first.Name, got.Name)
	assert.Equal(t, first.TemplateSlug, got.TemplateSlug)
	assert.Equal(t, first.From, got.From)
	assert.Equal(t, first.Variables, got.Variables)
	assert.Equal(t, model.CampaignDraft, got.Status)
	assert.Equal(t, audience.ID, got.AudienceID)
	assert.Equal(t, dom.ID, got.DomainID)
	assert.Equal(t, model.CampaignCounts{}, got.Counts)
	assert.Empty(t, got.ScheduleID)
	sameTime(t, at(1), got.CreatedAt)

	listed := collect(t, 1, func(p model.PageRequest) (model.Page[model.Campaign], error) {
		return stores.Campaigns.ListCampaigns(ctx, org.ID, p)
	})
	require.Len(t, listed, 2)
	assert.Equal(t, []model.CampaignID{second.ID, first.ID}, []model.CampaignID{listed[0].ID, listed[1].ID}, "newest first")

	_, err = stores.Campaigns.GetCampaign(ctx, org.ID, model.NewCampaignID(newUUID(t)))
	require.ErrorIs(t, err, model.ErrNotFound)
}

func campaignCreateRules(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	campaign, audience, dom := storedCampaign(ctx, t, stores, orgA.ID)

	require.ErrorIs(t, stores.Campaigns.CreateCampaign(ctx, orgA.ID, campaign), model.ErrConflict, "a campaign ID is unique")

	blank := campaignOf(t, dom, audience, 3)
	blank.Name = " "
	require.ErrorIs(t, stores.Campaigns.CreateCampaign(ctx, orgA.ID, blank), model.ErrInvalid)

	foreignDomain := storedDomain(ctx, t, stores, orgB.ID, 2, model.DomainActive)
	other := campaignOf(t, foreignDomain, audience, 4)
	other.OrgID = orgA.ID
	require.ErrorIs(t, stores.Campaigns.CreateCampaign(ctx, orgA.ID, other), model.ErrNotFound, "another organization's domain")

	foreignAudience := audienceInput(t, orgB.ID, 5, "theirs")
	require.NoError(t, stores.Contacts.CreateAudience(ctx, orgB.ID, foreignAudience))
	stray := campaignOf(t, dom, foreignAudience, 6)
	require.ErrorIs(t, stores.Campaigns.CreateCampaign(ctx, orgA.ID, stray), model.ErrNotFound, "another organization's audience")
}

func campaignTenantIsolation(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	mine, _, _ := storedCampaign(ctx, t, stores, orgA.ID)
	now := at(10)

	_, err := stores.Campaigns.GetCampaign(ctx, orgB.ID, mine.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Campaigns.TransitionCampaign(ctx, orgB.ID, mine.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignDraft}, To: model.CampaignScheduled, At: now,
	})
	require.ErrorIs(t, err, model.ErrNotFound)
	update := mine
	update.OrgID, update.Name = orgB.ID, "hijacked"
	_, err = stores.Campaigns.UpdateDraftCampaign(ctx, orgB.ID, update)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Campaigns.RecordCampaignBatch(ctx, orgB.ID, mine.ID, model.CampaignBatch{At: now})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Campaigns.CampaignRecipientOutcomes(ctx, orgB.ID, mine.ID, nil)
	require.ErrorIs(t, err, model.ErrNotFound)
	page, err := stores.Campaigns.ListCampaigns(ctx, orgB.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	got, err := stores.Campaigns.GetCampaign(ctx, orgA.ID, mine.ID)
	require.NoError(t, err)
	assert.Equal(t, "Spring sale", got.Name, "orgB changed nothing")
}

func campaignUpdateDraft(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	campaign, _, _ := storedCampaign(ctx, t, stores, org.ID)
	otherAudience := audienceInput(t, org.ID, 2, "vips")
	require.NoError(t, stores.Contacts.CreateAudience(ctx, org.ID, otherAudience))

	update := campaign
	update.Name, update.TemplateSlug, update.AudienceID = "Summer sale", "summer", otherAudience.ID
	update.Variables, update.UpdatedAt = map[string]any{"offer": "30%"}, at(5)
	got, err := stores.Campaigns.UpdateDraftCampaign(ctx, org.ID, update)
	require.NoError(t, err)
	assert.Equal(t, "Summer sale", got.Name)
	assert.Equal(t, otherAudience.ID, got.AudienceID)
	assert.Equal(t, map[string]any{"offer": "30%"}, got.Variables)
	sameTime(t, at(1), got.CreatedAt)
	sameTime(t, at(5), got.UpdatedAt)

	missing := update
	missing.AudienceID = model.NewAudienceID(newUUID(t))
	_, err = stores.Campaigns.UpdateDraftCampaign(ctx, org.ID, missing)
	require.ErrorIs(t, err, model.ErrNotFound, "an audience that does not exist")

	_, err = stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignDraft}, To: model.CampaignScheduled, At: at(6),
	})
	require.NoError(t, err)
	_, err = stores.Campaigns.UpdateDraftCampaign(ctx, org.ID, update)
	require.ErrorIs(t, err, model.ErrCampaignState, "only a draft can be edited")
}

func campaignTransitions(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	campaign, _, _ := storedCampaign(ctx, t, stores, org.ID)

	_, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignScheduled}, To: model.CampaignFanningOut, At: at(2),
	})
	require.ErrorIs(t, err, model.ErrCampaignState, "a draft is not scheduled")

	scheduled, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignDraft}, To: model.CampaignScheduled, At: at(3), ScheduledAt: at(100),
	})
	require.NoError(t, err)
	assert.Equal(t, model.CampaignScheduled, scheduled.Status)
	sameTime(t, at(100), scheduled.ScheduledAt)
	sameTime(t, at(3), scheduled.UpdatedAt)

	again, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignDraft, model.CampaignScheduled}, To: model.CampaignScheduled, At: at(4),
	})
	require.NoError(t, err, "moving to the status it has is a no-op")
	sameTime(t, at(3), again.UpdatedAt)

	running, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignScheduled, model.CampaignPaused}, To: model.CampaignFanningOut, At: at(5), StartedAt: at(5),
	})
	require.NoError(t, err)
	sameTime(t, at(5), running.StartedAt)

	paused, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignFanningOut}, To: model.CampaignPaused, At: at(6),
	})
	require.NoError(t, err)
	assert.Equal(t, model.CampaignPaused, paused.Status)
	resumed, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignPaused}, To: model.CampaignFanningOut, At: at(7), StartedAt: at(7),
	})
	require.NoError(t, err)
	sameTime(t, at(5), resumed.StartedAt, "the start of the fan-out is kept")

	failed, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignFanningOut}, To: model.CampaignFailed, At: at(8), CompletedAt: at(8), FailureReason: "TEMPLATE_NOT_FOUND",
	})
	require.NoError(t, err)
	assert.Equal(t, model.CampaignFailed, failed.Status)
	assert.Equal(t, "TEMPLATE_NOT_FOUND", failed.FailureReason)
	sameTime(t, at(8), failed.CompletedAt)

	_, err = stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignFanningOut}, To: model.CampaignPaused, At: at(9),
	})
	require.ErrorIs(t, err, model.ErrCampaignState, "a failed campaign stays failed")
	_, err = stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{From: []model.CampaignStatus{model.CampaignFailed}, To: "limbo", At: at(9)})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func fanningOutCampaign(ctx context.Context, t *testing.T, stores ports.Stores, orgID model.OrgID) model.Campaign {
	t.Helper()
	campaign, _, _ := storedCampaign(ctx, t, stores, orgID)
	_, err := stores.Campaigns.TransitionCampaign(ctx, orgID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignDraft}, To: model.CampaignFanningOut, At: at(2), StartedAt: at(2),
	})
	require.NoError(t, err)
	return campaign
}

func campaignRecordBatch(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	campaign := fanningOutCampaign(ctx, t, stores, org.ID)
	sent, suppressed, skipped := recipientOf(t, model.OutcomeSent), recipientOf(t, model.OutcomeSuppressed), recipientOf(t, model.OutcomeSkipped)
	sent.MessageID = model.NewMessageID(newUUID(t))
	skipped.Reason = "PENDING_CONSENT"
	batch := model.CampaignBatch{Cursor: "page-2", Recipients: []model.CampaignRecipient{sent, suppressed, skipped}, At: at(10)}

	got, err := stores.Campaigns.RecordCampaignBatch(ctx, org.ID, campaign.ID, batch)
	require.NoError(t, err)
	assert.Equal(t, model.CampaignCounts{Total: 3, Sent: 1, Suppressed: 1, Skipped: 1}, got.Counts)
	assert.Equal(t, "page-2", got.Cursor)

	// A repeated batch (a crash after the record, before the cursor was
	// read back) changes no count.
	again, err := stores.Campaigns.RecordCampaignBatch(ctx, org.ID, campaign.ID, batch)
	require.NoError(t, err)
	assert.Equal(t, got.Counts, again.Counts)

	// A batch that overlaps an earlier one counts only the new contact.
	fresh := recipientOf(t, model.OutcomeSent)
	overlap := model.CampaignBatch{Cursor: "page-3", Recipients: []model.CampaignRecipient{sent, fresh}, At: at(11)}
	third, err := stores.Campaigns.RecordCampaignBatch(ctx, org.ID, campaign.ID, overlap)
	require.NoError(t, err)
	assert.Equal(t, model.CampaignCounts{Total: 4, Sent: 2, Suppressed: 1, Skipped: 1}, third.Counts)
	assert.Equal(t, "page-3", third.Cursor)

	outcomes, err := stores.Campaigns.CampaignRecipientOutcomes(ctx, org.ID, campaign.ID,
		[]model.ContactID{sent.ContactID, skipped.ContactID, model.NewContactID(newUUID(t))})
	require.NoError(t, err)
	require.Len(t, outcomes, 2, "a contact without an outcome is absent")
	assert.Equal(t, model.OutcomeSent, outcomes[sent.ContactID].Outcome)
	assert.Equal(t, sent.MessageID, outcomes[sent.ContactID].MessageID)
	assert.Equal(t, "PENDING_CONSENT", outcomes[skipped.ContactID].Reason)

	tooMany := model.CampaignBatch{At: at(12), Recipients: make([]model.CampaignRecipient, model.CampaignBatchSize+1)}
	_, err = stores.Campaigns.RecordCampaignBatch(ctx, org.ID, campaign.ID, tooMany)
	require.ErrorIs(t, err, model.ErrInvalid)
	bad := model.CampaignBatch{At: at(12), Recipients: []model.CampaignRecipient{{ContactID: sent.ContactID, Outcome: "limbo"}}}
	_, err = stores.Campaigns.RecordCampaignBatch(ctx, org.ID, campaign.ID, bad)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func campaignRecordBatchState(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	campaign := fanningOutCampaign(ctx, t, stores, org.ID)
	_, err := stores.Campaigns.TransitionCampaign(ctx, org.ID, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignFanningOut}, To: model.CampaignPaused, At: at(5),
	})
	require.NoError(t, err)

	batch := model.CampaignBatch{Cursor: "x", Recipients: []model.CampaignRecipient{recipientOf(t, model.OutcomeSent)}, At: at(6)}
	_, err = stores.Campaigns.RecordCampaignBatch(ctx, org.ID, campaign.ID, batch)
	require.ErrorIs(t, err, model.ErrCampaignState, "a paused campaign records nothing")
	got, err := stores.Campaigns.GetCampaign(ctx, org.ID, campaign.ID)
	require.NoError(t, err)
	assert.Equal(t, model.CampaignCounts{}, got.Counts)
	assert.Empty(t, got.Cursor)
}

func campaignAudienceDelete(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	campaign, audience, _ := storedCampaign(ctx, t, stores, org.ID)
	require.NoError(t, stores.Contacts.DeleteAudience(ctx, org.ID, audience.ID))
	got, err := stores.Campaigns.GetCampaign(ctx, org.ID, campaign.ID)
	require.NoError(t, err)
	assert.Empty(t, got.AudienceID, "the campaign outlives its audience")
	assert.Equal(t, campaign.Name, got.Name)
}

func campaignDomainDelete(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	campaign, _, dom := storedCampaign(ctx, t, stores, org.ID)
	require.NoError(t, stores.Domains.DeleteDomain(ctx, org.ID, dom.ID))
	_, err := stores.Campaigns.GetCampaign(ctx, org.ID, campaign.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "a domain's campaigns go with it")
}
