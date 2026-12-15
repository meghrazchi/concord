//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func campaignKey(orgID model.OrgID, id model.CampaignID) (org, campaign uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if campaign, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("campaign")
	}
	return org, campaign, nil
}

func toCampaign(row *storedb.Campaign) (model.Campaign, error) {
	variables := map[string]any{}
	if err := json.Unmarshal(row.Variables, &variables); err != nil {
		return model.Campaign{}, fmt.Errorf("postgres: campaign variables: %w", errInternal)
	}
	campaign := model.Campaign{
		ID: model.NewCampaignID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), DomainID: model.NewDomainID(model.UUID(row.DomainID)),
		Name: row.Name, TemplateSlug: row.TemplateSlug, From: row.FromAddress, Variables: variables,
		Status: model.CampaignStatus(row.Status), Cursor: row.Cursor, FailureReason: derefString(row.FailureReason),
		Counts: model.CampaignCounts{
			Total: row.TotalCount, Sent: row.SentCount, Suppressed: row.SuppressedCount, Skipped: row.SkippedCount,
		},
		ScheduledAt: optionalTime(row.ScheduledAt), StartedAt: optionalTime(row.StartedAt), CompletedAt: optionalTime(row.CompletedAt),
		CreatedAt: utc(row.CreatedAt), UpdatedAt: utc(row.UpdatedAt),
	}
	if row.AudienceID != nil {
		campaign.AudienceID = model.NewAudienceID(model.UUID(*row.AudienceID))
	}
	if row.ScheduleID != nil {
		campaign.ScheduleID = model.NewScheduleID(model.UUID(*row.ScheduleID))
	}
	return campaign, nil
}

// campaignRefs resolves the domain and audience IDs of a campaign.
func campaignRefs(c *model.Campaign) (domain, audience uuid.UUID, err error) {
	if domain, err = fromModel(c.DomainID.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("domain")
	}
	if audience, err = fromModel(c.AudienceID.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("audience")
	}
	return domain, audience, nil
}

// CreateCampaign implements ports.CampaignStore. A domain or an audience
// that is not the tenant's fails its composite foreign key and is reported
// as not found.
func (v *view) CreateCampaign(ctx context.Context, orgID model.OrgID, campaign model.Campaign) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := campaign.Validate(orgID); err != nil {
		return err
	}
	org, id, err := campaignKey(orgID, campaign.ID)
	if err != nil {
		return model.Invalid("id", "malformed campaign id")
	}
	domain, audience, err := campaignRefs(&campaign)
	if err != nil {
		return err
	}
	variables, err := json.Marshal(nonNilVariables(campaign.Variables))
	if err != nil {
		return model.Invalid("variables", "cannot be encoded")
	}
	return v.tenantCall(ctx, "create campaign", orgID, true, func(q *storedb.Queries) error {
		return q.CreateCampaign(ctx, storedb.CreateCampaignParams{
			ID: id, OrgID: org, DomainID: domain, AudienceID: &audience, Name: campaign.Name, TemplateSlug: campaign.TemplateSlug,
			FromAddress: campaign.From, Variables: variables, CreatedAt: campaign.CreatedAt, UpdatedAt: campaign.UpdatedAt,
		})
	})
}

func nonNilVariables(variables map[string]any) map[string]any {
	if variables == nil {
		return map[string]any{}
	}
	return variables
}

// GetCampaign implements ports.CampaignStore.
func (v *view) GetCampaign(ctx context.Context, orgID model.OrgID, id model.CampaignID) (model.Campaign, error) {
	org, campaign, err := campaignKey(orgID, id)
	if err != nil {
		return model.Campaign{}, err
	}
	var row storedb.Campaign
	err = v.tenantCall(ctx, "get campaign", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetCampaign(ctx, storedb.GetCampaignParams{OrgID: org, ID: campaign})
		return err
	})
	if err != nil {
		return model.Campaign{}, err
	}
	return toCampaign(&row)
}

// ListCampaigns implements ports.CampaignStore.
func (v *view) ListCampaigns(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Campaign], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Campaign]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Campaign]{}, err
	}
	var rows []storedb.Campaign
	err = v.tenantCall(ctx, "list campaigns", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListCampaigns(ctx, storedb.ListCampaignsParams{OrgID: org, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page)})
		return err
	})
	if err != nil {
		return model.Page[model.Campaign]{}, err
	}
	var decodeErr error
	out := finishPage(rows, page,
		func(r storedb.Campaign) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.Campaign) model.Campaign {
			campaign, err := toCampaign(&r)
			decodeErr = errors.Join(decodeErr, err)
			return campaign
		})
	return out, decodeErr
}

// UpdateDraftCampaign implements ports.CampaignStore.
func (v *view) UpdateDraftCampaign(ctx context.Context, orgID model.OrgID, update model.Campaign) (model.Campaign, error) {
	org, id, err := campaignKey(orgID, update.ID)
	if err != nil {
		return model.Campaign{}, err
	}
	update.OrgID, update.Status = orgID, model.CampaignDraft
	if update.CreatedAt.IsZero() {
		update.CreatedAt = update.UpdatedAt
	}
	if err := update.Validate(orgID); err != nil {
		return model.Campaign{}, err
	}
	domain, audience, err := campaignRefs(&update)
	if err != nil {
		return model.Campaign{}, err
	}
	variables, err := json.Marshal(nonNilVariables(update.Variables))
	if err != nil {
		return model.Campaign{}, model.Invalid("variables", "cannot be encoded")
	}
	var row storedb.Campaign
	err = v.tenantCall(ctx, "update draft campaign", orgID, true, func(q *storedb.Queries) error {
		row, err = q.UpdateDraftCampaign(ctx, storedb.UpdateDraftCampaignParams{
			DomainID: domain, AudienceID: &audience, Name: update.Name, TemplateSlug: update.TemplateSlug, FromAddress: update.From,
			Variables: variables, UpdatedAt: update.UpdatedAt, OrgID: org, ID: id,
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		current, err := q.GetCampaign(ctx, storedb.GetCampaignParams{OrgID: org, ID: id})
		if err != nil {
			return err
		}
		return fmt.Errorf("update a %s campaign: %w", current.Status, model.ErrCampaignState)
	})
	if err != nil {
		return model.Campaign{}, err
	}
	return toCampaign(&row)
}

// TransitionCampaign implements ports.CampaignStore.
func (v *view) TransitionCampaign(ctx context.Context, orgID model.OrgID, id model.CampaignID, change model.CampaignTransition) (model.Campaign, error) {
	org, campaign, err := campaignKey(orgID, id)
	if err != nil {
		return model.Campaign{}, err
	}
	if !change.To.Valid() || change.At.IsZero() || len(change.From) == 0 {
		return model.Campaign{}, model.Invalid("transition", "a valid status, a time and the statuses to start from are required")
	}
	params := storedb.TransitionCampaignParams{
		ToStatus: string(change.To), Now: change.At, OrgID: org, ID: campaign, FailureReason: nullString(change.FailureReason),
		ScheduledAt: nullTime(change.ScheduledAt), StartedAt: nullTime(change.StartedAt), CompletedAt: nullTime(change.CompletedAt),
	}
	for _, from := range change.From {
		params.FromStatuses = append(params.FromStatuses, string(from))
	}
	if change.ScheduleID != "" {
		schedule, err := fromModel(change.ScheduleID.UUID())
		if err != nil {
			return model.Campaign{}, model.Invalid("schedule_id", "malformed schedule id")
		}
		params.ScheduleID = &schedule
	}
	var row storedb.Campaign
	err = v.tenantCall(ctx, "transition campaign", orgID, true, func(q *storedb.Queries) error {
		row, err = q.TransitionCampaign(ctx, params)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// No row moved: the campaign is missing, already in the new status
		// (a retry, which succeeds) or in a status the change refuses.
		row, err = q.GetCampaign(ctx, storedb.GetCampaignParams{OrgID: org, ID: campaign})
		if err != nil {
			return err
		}
		if row.Status == string(change.To) && slices.Contains(params.FromStatuses, row.Status) {
			return nil
		}
		return fmt.Errorf("move a %s campaign to %s: %w", row.Status, change.To, model.ErrCampaignState)
	})
	if err != nil {
		return model.Campaign{}, err
	}
	return toCampaign(&row)
}

// insertParams turns the recipients of a batch into the parallel arrays of
// the insert.
func insertParams(org, campaign uuid.UUID, batch *model.CampaignBatch) (storedb.InsertCampaignRecipientsParams, error) {
	insert := storedb.InsertCampaignRecipientsParams{OrgID: org, CampaignID: campaign, CreatedAt: batch.At}
	for _, recipient := range batch.Recipients {
		contact, err := fromModel(recipient.ContactID.UUID())
		if err != nil {
			return insert, model.Invalid("contact_id", "malformed contact id")
		}
		messageID := ""
		if recipient.MessageID != "" {
			message, err := fromModel(recipient.MessageID.UUID())
			if err != nil {
				return insert, model.Invalid("message_id", "malformed message id")
			}
			messageID = message.String()
		}
		insert.ContactIds = append(insert.ContactIds, contact)
		insert.Outcomes = append(insert.Outcomes, string(recipient.Outcome))
		insert.Reasons = append(insert.Reasons, recipient.Reason)
		insert.MessageIds = append(insert.MessageIds, messageID)
	}
	return insert, nil
}

// RecordCampaignBatch implements ports.CampaignStore. The row lock on the
// campaign orders the batch against a concurrent pause or cancel, the
// recipients are inserted with ON CONFLICT DO NOTHING and only the rows that
// were inserted move the counters, all in one transaction.
func (v *view) RecordCampaignBatch(ctx context.Context, orgID model.OrgID, id model.CampaignID, batch model.CampaignBatch) (model.Campaign, error) {
	org, campaign, err := campaignKey(orgID, id)
	if err != nil {
		return model.Campaign{}, err
	}
	if err := batch.Validate(); err != nil {
		return model.Campaign{}, err
	}
	insert, err := insertParams(org, campaign, &batch)
	if err != nil {
		return model.Campaign{}, err
	}
	var row storedb.Campaign
	err = v.tenantCall(ctx, "record campaign batch", orgID, true, func(queries *storedb.Queries) error {
		status, err := queries.LockCampaignStatus(ctx, storedb.LockCampaignStatusParams{OrgID: org, ID: campaign})
		if err != nil {
			return err
		}
		if status != string(model.CampaignFanningOut) {
			return fmt.Errorf("record a batch of a %s campaign: %w", status, model.ErrCampaignState)
		}
		var added model.CampaignCounts
		if len(insert.ContactIds) > 0 {
			inserted, err := queries.InsertCampaignRecipients(ctx, insert)
			if err != nil {
				return err
			}
			added = model.CampaignCounts{
				Total: inserted.Total, Sent: inserted.Sent, Suppressed: inserted.Suppressed, Skipped: inserted.Skipped,
			}
		}
		row, err = queries.AddCampaignProgress(ctx, storedb.AddCampaignProgressParams{
			AddedTotal: added.Total, AddedSent: added.Sent, AddedSuppressed: added.Suppressed, AddedSkipped: added.Skipped,
			Cursor: batch.Cursor, Now: batch.At, OrgID: org, ID: campaign,
		})
		return err
	})
	if err != nil {
		return model.Campaign{}, err
	}
	return toCampaign(&row)
}

// CampaignRecipientOutcomes implements ports.CampaignStore.
func (v *view) CampaignRecipientOutcomes(ctx context.Context, orgID model.OrgID, id model.CampaignID, contacts []model.ContactID) (map[model.ContactID]model.CampaignRecipient, error) {
	org, campaign, err := campaignKey(orgID, id)
	if err != nil {
		return nil, err
	}
	if len(contacts) > model.CampaignBatchSize {
		return nil, model.Invalid("contacts", "at most 100 contacts")
	}
	ids := make([]uuid.UUID, len(contacts))
	for i, contact := range contacts {
		if ids[i], err = fromModel(contact.UUID()); err != nil {
			return nil, model.Invalid("contact_id", "malformed contact id")
		}
	}
	var rows []storedb.ListCampaignRecipientOutcomesRow
	err = v.tenantCall(ctx, "list campaign outcomes", orgID, false, func(q *storedb.Queries) error {
		if _, err := q.GetCampaign(ctx, storedb.GetCampaignParams{OrgID: org, ID: campaign}); err != nil {
			return err
		}
		rows, err = q.ListCampaignRecipientOutcomes(ctx, storedb.ListCampaignRecipientOutcomesParams{OrgID: org, CampaignID: campaign, ContactIds: ids})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make(map[model.ContactID]model.CampaignRecipient, len(rows))
	for i := range rows {
		contact := model.NewContactID(model.UUID(rows[i].ContactID))
		recipient := model.CampaignRecipient{ContactID: contact, Outcome: model.CampaignOutcome(rows[i].Outcome), Reason: derefString(rows[i].Reason)}
		if rows[i].MessageID != nil {
			recipient.MessageID = model.NewMessageID(model.UUID(*rows[i].MessageID))
		}
		out[contact] = recipient
	}
	return out, nil
}
