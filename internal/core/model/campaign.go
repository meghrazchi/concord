package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrCampaignState: the campaign's status does not allow the change
// (editing one that was scheduled, pausing a finished one). Adapters map it
// to the reason CAMPAIGN_STATE_CONFLICT.
var ErrCampaignState = errors.New("campaign status does not allow this change")

// CampaignID identifies a campaign ("cmp_...").
type CampaignID string

// NewCampaignID formats u as a CampaignID.
func NewCampaignID(u UUID) CampaignID { return CampaignID(formatID(PrefixCampaign, u)) }

// ParseCampaignID validates s and returns it as a CampaignID.
func ParseCampaignID(s string) (CampaignID, error) {
	return parseTyped[CampaignID](PrefixCampaign, "campaign_id", s)
}

// UUID returns the underlying UUID.
func (id CampaignID) UUID() (UUID, error) { return parseID(PrefixCampaign, "campaign_id", string(id)) }

// Limits of campaigns.
const (
	// MaxCampaignNameLen bounds a campaign name in characters.
	MaxCampaignNameLen = 120
	// MaxCampaignVariablesBytes bounds the encoded campaign-wide template
	// variables.
	MaxCampaignVariablesBytes = 16 << 10
	// MaxCampaignHorizon is how far ahead a campaign may be scheduled.
	MaxCampaignHorizon = 366 * 24 * time.Hour
	// CampaignBatchSize is how many contacts one fan-out batch handles: one
	// transaction records its outcomes and moves the cursor.
	CampaignBatchSize = 100
)

// CampaignStatus is the lifecycle state of a campaign.
type CampaignStatus string

// Campaign statuses (PLAN.md §3 campaigns.status, plus canceled and failed).
const (
	// CampaignDraft can still be edited; nothing is sent.
	CampaignDraft CampaignStatus = "draft"
	// CampaignScheduled waits for its send time (a one-off schedule).
	CampaignScheduled CampaignStatus = "scheduled"
	// CampaignFanningOut is being resolved and handed to the send path in
	// batches by a claimed run of its schedule.
	CampaignFanningOut CampaignStatus = "fanning_out"
	// CampaignPaused was held back by its owner; resuming continues at the
	// cursor.
	CampaignPaused CampaignStatus = "paused"
	// CampaignCompleted: every contact of the audience has an outcome.
	CampaignCompleted CampaignStatus = "completed"
	// CampaignCanceled was ended by its owner.
	CampaignCanceled CampaignStatus = "canceled"
	// CampaignFailed cannot send (its template or audience is gone, its
	// domain no longer verified) or kept failing; FailureReason says why.
	CampaignFailed CampaignStatus = "failed"
)

// Valid reports whether s is a known status.
func (s CampaignStatus) Valid() bool {
	switch s {
	case CampaignDraft, CampaignScheduled, CampaignFanningOut, CampaignPaused, CampaignCompleted, CampaignCanceled, CampaignFailed:
		return true
	default:
		return false
	}
}

// Finished reports whether the campaign will never send again.
func (s CampaignStatus) Finished() bool {
	return s == CampaignCompleted || s == CampaignCanceled || s == CampaignFailed
}

// CampaignOutcome is what became of one contact of a campaign.
type CampaignOutcome string

// Contact outcomes of a campaign.
const (
	// OutcomeSent: the message was accepted by the send path.
	OutcomeSent CampaignOutcome = "sent"
	// OutcomeSuppressed: the contact unsubscribed, bounced, complained or
	// its address is suppressed for marketing mail.
	OutcomeSuppressed CampaignOutcome = "suppressed"
	// OutcomeSkipped: the contact cannot receive this campaign yet (double
	// opt-in pending, no consent) or a gate refused the message.
	OutcomeSkipped CampaignOutcome = "skipped"
)

// Valid reports whether o is a known outcome.
func (o CampaignOutcome) Valid() bool {
	return o == OutcomeSent || o == OutcomeSuppressed || o == OutcomeSkipped
}

// CampaignCounts is the progress of a campaign's fan-out.
type CampaignCounts struct {
	// Total is the number of contacts that have an outcome.
	Total int64
	// Sent, Suppressed and Skipped split Total by outcome.
	Sent, Suppressed, Skipped int64
}

// Add returns the counts with one more contact of outcome.
func (c CampaignCounts) Add(outcome CampaignOutcome) CampaignCounts {
	c.Total++
	switch outcome {
	case OutcomeSent:
		c.Sent++
	case OutcomeSuppressed:
		c.Suppressed++
	case OutcomeSkipped:
		c.Skipped++
	}
	return c
}

// Campaign is one marketing send of a template to an audience.
type Campaign struct {
	// ID is the campaign ID.
	ID CampaignID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the sending domain; From must be on it.
	DomainID DomainID
	// AudienceID is the audience the campaign goes to; empty once that
	// audience was deleted.
	AudienceID AudienceID
	// ScheduleID is the one-off schedule that runs the campaign; empty
	// while it is a draft.
	ScheduleID ScheduleID
	// Name labels the campaign for its owner.
	Name string
	// TemplateSlug names the marketing template, rendered per contact at
	// send time from its published version.
	TemplateSlug string
	// From is the sender, "Name <user@domain>".
	From string
	// Variables are template variables shared by every recipient; a
	// contact's own attributes override them.
	Variables map[string]any
	// Status is the lifecycle state.
	Status CampaignStatus
	// Cursor is the audience-listing cursor the fan-out resumes from
	// (internal; empty at the start and after the last page).
	Cursor string
	// FailureReason is a reason code when Status is failed.
	FailureReason string
	// Counts is the fan-out progress.
	Counts CampaignCounts
	// ScheduledAt is when the campaign was set to send; StartedAt when its
	// fan-out began; CompletedAt when it finished.
	ScheduledAt, StartedAt, CompletedAt time.Time
	// CreatedAt and UpdatedAt are the row's times.
	CreatedAt, UpdatedAt time.Time
}

// ValidateCampaignName checks a campaign name: 1 to MaxCampaignNameLen
// characters of valid text without control characters or surrounding space.
func ValidateCampaignName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name || utf8.RuneCountInString(name) > MaxCampaignNameLen ||
		!utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return Invalid("name", fmt.Sprintf("must be 1-%d characters without control characters or surrounding spaces", MaxCampaignNameLen))
	}
	return nil
}

// ValidateCampaignVariables checks the campaign-wide template variables:
// JSON of at most MaxCampaignVariablesBytes.
func ValidateCampaignVariables(variables map[string]any) error {
	if len(variables) == 0 {
		return nil
	}
	encoded, err := json.Marshal(variables)
	if err != nil || len(encoded) > MaxCampaignVariablesBytes {
		return Invalid("variables", "must be JSON of at most 16 KiB")
	}
	return nil
}

// Validate applies the rules every store driver enforces before it stores c
// as a new draft.
func (c *Campaign) Validate(orgID OrgID) error {
	switch {
	case c.ID == "" || c.DomainID == "" || c.AudienceID == "" || orgID == "" || c.OrgID != orgID:
		return Invalid("campaign", "id, domain_id and audience_id are required and org_id must match the tenant")
	case c.TemplateSlug == "" || c.From == "":
		return Invalid("campaign", "template_slug and from are required")
	case c.CreatedAt.IsZero() || c.UpdatedAt.IsZero():
		return Invalid("campaign", "created_at and updated_at are required")
	case !c.Status.Valid():
		return Invalid("status", "unknown campaign status")
	}
	if err := ValidateCampaignName(c.Name); err != nil {
		return err
	}
	return ValidateCampaignVariables(c.Variables)
}

// CampaignTransition is a conditional status change.
type CampaignTransition struct {
	// From lists the statuses the change may start from.
	From []CampaignStatus
	// To is the new status.
	To CampaignStatus
	// At is the change time.
	At time.Time
	// ScheduleID, when set, replaces the campaign's schedule.
	ScheduleID ScheduleID
	// ScheduledAt, when not zero, replaces the planned send time.
	ScheduledAt time.Time
	// StartedAt, when not zero and the campaign has none, sets the start
	// of the fan-out.
	StartedAt time.Time
	// CompletedAt, when not zero, sets the end of the campaign.
	CompletedAt time.Time
	// FailureReason is the reason code of a move to failed.
	FailureReason string
}

// CampaignRecipient is the outcome of one contact.
type CampaignRecipient struct {
	// ContactID is the contact.
	ContactID ContactID
	// Outcome says what became of it.
	Outcome CampaignOutcome
	// Reason is a reason code or short fixed token for suppressed and
	// skipped outcomes; never an address.
	Reason string
	// MessageID is the accepted message of a sent outcome.
	MessageID MessageID
}

// CampaignBatch is one step of a fan-out: the outcomes of up to
// CampaignBatchSize contacts and the cursor that follows them.
type CampaignBatch struct {
	// Cursor is where the next batch starts ("" after the last page).
	Cursor string
	// Recipients are the outcomes of this batch.
	Recipients []CampaignRecipient
	// At is the recording time.
	At time.Time
}

// Validate applies the rules every store driver enforces to a batch.
func (b *CampaignBatch) Validate() error {
	if b.At.IsZero() || len(b.Recipients) > CampaignBatchSize || len(b.Cursor) > 512 {
		return Invalid("batch", "at is required, at most 100 recipients and a cursor of at most 512 bytes")
	}
	for i := range b.Recipients {
		if b.Recipients[i].ContactID == "" || !b.Recipients[i].Outcome.Valid() || len(b.Recipients[i].Reason) > 64 {
			return Invalid("batch", "every recipient needs a contact and a valid outcome")
		}
	}
	return nil
}
