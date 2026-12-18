package memory

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/meghrazchi/concord/internal/core/model"
)

// campaignTables are the campaigns and the recorded outcomes of their
// contacts.
type campaignTables struct {
	campaigns  map[model.CampaignID]model.Campaign
	recipients map[model.CampaignID]map[model.ContactID]model.CampaignRecipient
}

func newCampaignTables() campaignTables {
	return campaignTables{
		campaigns:  map[model.CampaignID]model.Campaign{},
		recipients: map[model.CampaignID]map[model.ContactID]model.CampaignRecipient{},
	}
}

func (t campaignTables) clone() campaignTables {
	out := campaignTables{
		campaigns:  make(map[model.CampaignID]model.Campaign, len(t.campaigns)),
		recipients: make(map[model.CampaignID]map[model.ContactID]model.CampaignRecipient, len(t.recipients)),
	}
	for id := range t.campaigns {
		out.campaigns[id] = cloneCampaign(t.campaigns[id])
	}
	for id, rows := range t.recipients {
		out.recipients[id] = maps.Clone(rows)
	}
	return out
}

func cloneCampaign(c model.Campaign) model.Campaign {
	c.Variables = maps.Clone(c.Variables)
	return c
}

// removeDomainCampaigns deletes the campaigns of a domain, like the foreign
// key with ON DELETE CASCADE. s.mu must be held.
func (s *view) removeDomainCampaigns(id model.DomainID) {
	for campaignID := range s.campaignRows.campaigns {
		if s.campaignRows.campaigns[campaignID].DomainID == id {
			delete(s.campaignRows.campaigns, campaignID)
			delete(s.campaignRows.recipients, campaignID)
		}
	}
}

// removeOrganizationCampaigns deletes the campaigns of an organization.
// s.mu must be held.
func (s *view) removeOrganizationCampaigns(id model.OrgID) {
	for campaignID := range s.campaignRows.campaigns {
		if s.campaignRows.campaigns[campaignID].OrgID == id {
			delete(s.campaignRows.campaigns, campaignID)
			delete(s.campaignRows.recipients, campaignID)
		}
	}
}

// clearAudienceCampaigns forgets a deleted audience in the campaigns that
// used it, like ON DELETE SET NULL. s.mu must be held.
func (s *view) clearAudienceCampaigns(id model.AudienceID) {
	for campaignID := range s.campaignRows.campaigns {
		if campaign := s.campaignRows.campaigns[campaignID]; campaign.AudienceID == id {
			campaign.AudienceID = ""
			s.campaignRows.campaigns[campaignID] = campaign
		}
	}
}

// campaign must be called with s.mu held.
func (s *view) campaign(orgID model.OrgID, id model.CampaignID) (model.Campaign, error) {
	campaign, ok := s.campaignRows.campaigns[id]
	if !ok || campaign.OrgID != orgID {
		return model.Campaign{}, notFound("campaign")
	}
	return campaign, nil
}

// CreateCampaign implements ports.CampaignStore.
func (s *view) CreateCampaign(ctx context.Context, orgID model.OrgID, campaign model.Campaign) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := campaign.Validate(orgID); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	if _, err := s.domain(orgID, campaign.DomainID); err != nil {
		return err
	}
	if _, err := s.audience(orgID, campaign.AudienceID); err != nil {
		return err
	}
	if _, dup := s.campaignRows.campaigns[campaign.ID]; dup {
		return conflict("campaign id")
	}
	s.campaignRows.campaigns[campaign.ID] = cloneCampaign(campaign)
	return nil
}

// GetCampaign implements ports.CampaignStore.
func (s *view) GetCampaign(ctx context.Context, orgID model.OrgID, id model.CampaignID) (model.Campaign, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Campaign{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	campaign, err := s.campaign(orgID, id)
	if err != nil {
		return model.Campaign{}, err
	}
	return cloneCampaign(campaign), nil
}

// ListCampaigns implements ports.CampaignStore.
func (s *view) ListCampaigns(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Campaign], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.Campaign]{}, err
	}
	s.mu.RLock()
	var items []model.Campaign
	for id := range s.campaignRows.campaigns {
		if campaign := s.campaignRows.campaigns[id]; campaign.OrgID == orgID {
			items = append(items, cloneCampaign(campaign))
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(c model.Campaign) sortKey { return sortKey{t: c.CreatedAt, id: string(c.ID)} }, true, page)
}

// UpdateDraftCampaign implements ports.CampaignStore.
func (s *view) UpdateDraftCampaign(ctx context.Context, orgID model.OrgID, update model.Campaign) (model.Campaign, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Campaign{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.campaign(orgID, update.ID)
	if err != nil {
		return model.Campaign{}, err
	}
	if current.Status != model.CampaignDraft {
		return model.Campaign{}, fmt.Errorf("memory: campaign: %w", model.ErrCampaignState)
	}
	if _, err := s.domain(orgID, update.DomainID); err != nil {
		return model.Campaign{}, err
	}
	if _, err := s.audience(orgID, update.AudienceID); err != nil {
		return model.Campaign{}, err
	}
	update.OrgID, update.Status, update.CreatedAt = orgID, model.CampaignDraft, current.CreatedAt
	if err := update.Validate(orgID); err != nil {
		return model.Campaign{}, fmt.Errorf("memory: %w", err)
	}
	s.campaignRows.campaigns[update.ID] = cloneCampaign(update)
	return cloneCampaign(update), nil
}

// TransitionCampaign implements ports.CampaignStore.
func (s *view) TransitionCampaign(ctx context.Context, orgID model.OrgID, id model.CampaignID, change model.CampaignTransition) (model.Campaign, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Campaign{}, err
	}
	if !change.To.Valid() || change.At.IsZero() {
		return model.Campaign{}, fmt.Errorf("memory: %w", model.Invalid("transition", "a valid status and a time are required"))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	campaign, err := s.campaign(orgID, id)
	if err != nil {
		return model.Campaign{}, err
	}
	if !slices.Contains(change.From, campaign.Status) {
		return model.Campaign{}, fmt.Errorf("memory: campaign: %w", model.ErrCampaignState)
	}
	if campaign.Status == change.To {
		return cloneCampaign(campaign), nil
	}
	campaign.Status, campaign.UpdatedAt = change.To, change.At
	if change.ScheduleID != "" {
		campaign.ScheduleID = change.ScheduleID
	}
	if !change.ScheduledAt.IsZero() {
		campaign.ScheduledAt = change.ScheduledAt
	}
	if !change.StartedAt.IsZero() && campaign.StartedAt.IsZero() {
		campaign.StartedAt = change.StartedAt
	}
	if !change.CompletedAt.IsZero() {
		campaign.CompletedAt = change.CompletedAt
	}
	campaign.FailureReason = change.FailureReason
	s.campaignRows.campaigns[id] = campaign
	return cloneCampaign(campaign), nil
}

// RecordCampaignBatch implements ports.CampaignStore.
func (s *view) RecordCampaignBatch(ctx context.Context, orgID model.OrgID, id model.CampaignID, batch model.CampaignBatch) (model.Campaign, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Campaign{}, err
	}
	if err := batch.Validate(); err != nil {
		return model.Campaign{}, fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	campaign, err := s.campaign(orgID, id)
	if err != nil {
		return model.Campaign{}, err
	}
	if campaign.Status != model.CampaignFanningOut {
		return model.Campaign{}, fmt.Errorf("memory: campaign: %w", model.ErrCampaignState)
	}
	rows := s.campaignRows.recipients[id]
	if rows == nil {
		rows = map[model.ContactID]model.CampaignRecipient{}
		s.campaignRows.recipients[id] = rows
	}
	for _, recipient := range batch.Recipients {
		if _, seen := rows[recipient.ContactID]; seen {
			continue
		}
		rows[recipient.ContactID] = recipient
		campaign.Counts = campaign.Counts.Add(recipient.Outcome)
	}
	campaign.Cursor, campaign.UpdatedAt = batch.Cursor, batch.At
	s.campaignRows.campaigns[id] = campaign
	return cloneCampaign(campaign), nil
}

// CampaignRecipientOutcomes implements ports.CampaignStore.
func (s *view) CampaignRecipientOutcomes(ctx context.Context, orgID model.OrgID, id model.CampaignID, contacts []model.ContactID) (map[model.ContactID]model.CampaignRecipient, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	if len(contacts) > model.CampaignBatchSize {
		return nil, fmt.Errorf("memory: %w", model.Invalid("contacts", "at most 100 contacts"))
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, err := s.campaign(orgID, id); err != nil {
		return nil, err
	}
	out := make(map[model.ContactID]model.CampaignRecipient, len(contacts))
	for _, contact := range contacts {
		if recipient, ok := s.campaignRows.recipients[id][contact]; ok {
			out[contact] = recipient
		}
	}
	return out, nil
}
