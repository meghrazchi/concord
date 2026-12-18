package concord

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"time"
)

// CampaignCounts is the progress of a campaign's fan-out.
type CampaignCounts struct {
	// Total is the number of contacts handled so far.
	Total int64 `json:"total"`
	// Sent were accepted by the send path.
	Sent int64 `json:"sent"`
	// Suppressed were unsubscribed, bounced, complained or on a suppression list.
	Suppressed int64 `json:"suppressed"`
	// Skipped were not eligible, for example pending confirmation.
	Skipped int64 `json:"skipped"`
}

// Campaign is one marketing send to an audience.
type Campaign struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	DomainID string `json:"domain_id"`
	// AudienceID is empty once the audience is deleted.
	AudienceID   string         `json:"audience_id,omitempty"`
	TemplateSlug string         `json:"template_slug"`
	From         string         `json:"from"`
	Variables    map[string]any `json:"variables,omitempty"`
	// Status is draft, scheduled, fanning_out, paused, completed, canceled or failed.
	Status string `json:"status"`
	// FailureReason says why a campaign paused or failed.
	FailureReason string         `json:"failure_reason,omitempty"`
	Counts        CampaignCounts `json:"counts"`
	ScheduleID    string         `json:"schedule_id,omitempty"`
	ScheduledAt   *time.Time     `json:"scheduled_at,omitempty"`
	StartedAt     *time.Time     `json:"started_at,omitempty"`
	CompletedAt   *time.Time     `json:"completed_at,omitempty"`
	CreatedAt     *time.Time     `json:"created_at,omitempty"`
	UpdatedAt     *time.Time     `json:"updated_at,omitempty"`
}

// CreateCampaignRequest is the body of POST /v1/campaigns.
type CreateCampaignRequest struct {
	Name     string `json:"name"`
	DomainID string `json:"domain_id"`
	// AudienceID is the audience the campaign goes to.
	AudienceID string `json:"audience_id"`
	// TemplateSlug is a published marketing template.
	TemplateSlug string `json:"template_slug"`
	// From is the sender, on the domain.
	From string `json:"from"`
	// Variables are shared by every recipient; contact attributes win.
	Variables map[string]any `json:"variables,omitempty"`
}

// UpdateCampaignRequest changes a draft. Empty fields keep their value.
type UpdateCampaignRequest struct {
	Name         string `json:"name,omitempty"`
	DomainID     string `json:"domain_id,omitempty"`
	AudienceID   string `json:"audience_id,omitempty"`
	TemplateSlug string `json:"template_slug,omitempty"`
	From         string `json:"from,omitempty"`
	// Variables replaces the stored variables when not nil and not empty.
	Variables map[string]any `json:"variables,omitempty"`
}

type scheduleCampaignRequest struct {
	SendAt *time.Time `json:"send_at,omitempty"`
}

// CreateCampaign creates a draft (POST /v1/campaigns). Nothing is sent until
// ScheduleCampaign. Pass IdempotencyKey to make a retry return the same draft.
func (c *Client) CreateCampaign(ctx context.Context, req *CreateCampaignRequest, opts ...CallOption) (*Campaign, error) {
	if req == nil || req.Name == "" || req.DomainID == "" || req.AudienceID == "" || req.TemplateSlug == "" || req.From == "" {
		return nil, errors.New("concord: campaign name, domain_id, audience_id, template_slug and from are required")
	}
	var out Campaign
	if err := c.do(ctx, http.MethodPost, "/v1/campaigns", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetCampaign returns a campaign with its progress counts.
func (c *Client) GetCampaign(ctx context.Context, id string) (*Campaign, error) {
	return c.sendCampaign(ctx, http.MethodGet, id, "", nil)
}

// ListCampaigns returns one page of campaigns, newest first.
func (c *Client) ListCampaigns(ctx context.Context, o *ListOptions) (*Page[Campaign], error) {
	return getPage[Campaign](ctx, c, "/v1/campaigns", o.values())
}

// Campaigns iterates over all campaigns.
func (c *Client) Campaigns(ctx context.Context, o *ListOptions) iter.Seq2[Campaign, error] {
	var base ListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base, func(lo *ListOptions) (*Page[Campaign], error) { return c.ListCampaigns(ctx, lo) })
}

// UpdateCampaign changes a draft (PATCH /v1/campaigns/{id}). Any other status
// is refused with ErrCampaignState.
func (c *Client) UpdateCampaign(ctx context.Context, id string, req *UpdateCampaignRequest) (*Campaign, error) {
	if req == nil {
		return nil, errors.New("concord: campaign update is required")
	}
	return c.sendCampaign(ctx, http.MethodPatch, id, "", req)
}

// ScheduleCampaign sends a draft at sendAt, or now when sendAt is nil
// (POST /v1/campaigns/{id}/schedule). It needs the send:mkt scope.
func (c *Client) ScheduleCampaign(ctx context.Context, id string, sendAt *time.Time) (*Campaign, error) {
	return c.sendCampaign(ctx, http.MethodPost, id, "/schedule", &scheduleCampaignRequest{SendAt: sendAt})
}

// PauseCampaign stops a campaign before its next batch. Pausing a paused
// campaign succeeds.
func (c *Client) PauseCampaign(ctx context.Context, id string) (*Campaign, error) {
	return c.sendCampaign(ctx, http.MethodPost, id, "/pause", nil)
}

// ResumeCampaign continues a paused campaign where it stopped; recipients
// already handled are not sent twice.
func (c *Client) ResumeCampaign(ctx context.Context, id string) (*Campaign, error) {
	return c.sendCampaign(ctx, http.MethodPost, id, "/resume", nil)
}

// CancelCampaign ends a campaign for good; messages already accepted are not
// recalled.
func (c *Client) CancelCampaign(ctx context.Context, id string) (*Campaign, error) {
	return c.sendCampaign(ctx, http.MethodPost, id, "/cancel", nil)
}

func (c *Client) sendCampaign(ctx context.Context, method, id, suffix string, body any) (*Campaign, error) {
	if err := requireID("campaign id", id); err != nil {
		return nil, err
	}
	var out Campaign
	if err := c.do(ctx, method, "/v1/campaigns/"+esc(id)+suffix, nil, body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}
