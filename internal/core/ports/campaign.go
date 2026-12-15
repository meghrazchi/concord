package ports

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
)

// CampaignStore persists campaigns and the progress of their fan-out. The
// contract suite is porttest.RunCampaignStoreSuite.
//
// A campaign has no timing or fencing of its own: its send time is a one-off
// schedule (ScheduleStore) whose lease epoch fences every run. The store only
// guarantees that a contact is recorded once per campaign, so the counters
// are right however often a run repeats a batch.
type CampaignStore interface {
	// CreateCampaign stores c, a draft with zero counts, in orgID. Errors:
	// ErrNotFound when the domain or the audience is not the organization's;
	// ErrConflict when the ID exists; ErrInvalid (Campaign.Validate).
	CreateCampaign(ctx context.Context, orgID model.OrgID, c model.Campaign) error
	// GetCampaign returns one campaign of orgID. Errors: ErrNotFound.
	GetCampaign(ctx context.Context, orgID model.OrgID, id model.CampaignID) (model.Campaign, error)
	// ListCampaigns returns orgID's campaigns, newest first.
	ListCampaigns(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Campaign], error)
	// UpdateDraftCampaign replaces the name, template, sender, variables,
	// domain and audience of a draft with those of c and returns the stored
	// campaign. Errors: ErrNotFound (the campaign, or the new domain or
	// audience); ErrCampaignState when the campaign is not a draft;
	// ErrInvalid.
	UpdateDraftCampaign(ctx context.Context, orgID model.OrgID, c model.Campaign) (model.Campaign, error)
	// TransitionCampaign moves a campaign to t.To in one conditional update,
	// only when its status is one of t.From, and applies the optional fields
	// of t. Moving to the status it already has (and t.From allows) writes
	// nothing and succeeds. Errors: ErrNotFound; ErrCampaignState; ErrInvalid.
	TransitionCampaign(ctx context.Context, orgID model.OrgID, id model.CampaignID, t model.CampaignTransition) (model.Campaign, error)
	// RecordCampaignBatch records the outcomes of one fan-out batch and moves
	// the cursor, in one transaction, only while the campaign is
	// fanning_out. A contact that already has an outcome is left alone and
	// not counted again, so repeating a batch changes nothing. It returns
	// the campaign with its counts. Errors: ErrNotFound; ErrCampaignState
	// when the campaign is no longer fanning out (paused or canceled
	// meanwhile); ErrInvalid (CampaignBatch.Validate).
	RecordCampaignBatch(ctx context.Context, orgID model.OrgID, id model.CampaignID, batch model.CampaignBatch) (model.Campaign, error)
	// CampaignRecipientOutcomes returns the recorded outcome of each given
	// contact of the campaign; contacts without one are absent. At most
	// model.CampaignBatchSize contacts. Errors: ErrNotFound; ErrInvalid.
	CampaignRecipientOutcomes(ctx context.Context, orgID model.OrgID, id model.CampaignID, contacts []model.ContactID) (map[model.ContactID]model.CampaignRecipient, error)
}
