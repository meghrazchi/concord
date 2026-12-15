package toolstest

import (
	"context"
	"strconv"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// CampaignCreates returns copies of the recorded CreateCampaign requests.
func (c *Core) CampaignCreates() []*corev1.CreateCampaignRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*corev1.CreateCampaignRequest, 0, len(c.campaignCreates))
	for _, req := range c.campaignCreates {
		out = append(out, proto.CloneOf(req))
	}
	return out
}

// CreateCampaign implements CampaignService (campaign:draft): it requires an
// idempotency key and an existing domain, and answers a draft.
func (c *Core) CreateCampaign(_ context.Context, req *connect.Request[corev1.CreateCampaignRequest]) (*connect.Response[corev1.CreateCampaignResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "campaign:draft"); err != nil {
		return nil, err
	}
	if req.Msg.GetIdempotencyKey() == "" {
		return nil, reason.Errorf(reason.InvalidArgument, "idempotency_key is required")
	}
	if _, err := c.domain(req.Msg.GetDomainId()); err != nil {
		return nil, err
	}
	c.campaignCreates = append(c.campaignCreates, proto.CloneOf(req.Msg))
	campaign := &corev1.Campaign{
		Id: "cmp_" + strconv.Itoa(len(c.campaignCreates)), Name: req.Msg.GetName(), DomainId: req.Msg.GetDomainId(),
		AudienceId: req.Msg.GetAudienceId(), TemplateSlug: req.Msg.GetTemplateSlug(), From: req.Msg.GetFrom(),
		Variables: proto.CloneOf(req.Msg.GetVariables()), Status: corev1.CampaignStatus_CAMPAIGN_STATUS_DRAFT,
		Counts: &corev1.CampaignCounts{}, CreateTime: timestamppb.New(mustTime()),
	}
	c.Campaigns = append([]*corev1.Campaign{campaign}, c.Campaigns...)
	return connect.NewResponse(&corev1.CreateCampaignResponse{Campaign: proto.CloneOf(campaign)}), nil
}

// GetCampaign implements CampaignService (campaign:read).
func (c *Core) GetCampaign(_ context.Context, req *connect.Request[corev1.GetCampaignRequest]) (*connect.Response[corev1.GetCampaignResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "campaign:read"); err != nil {
		return nil, err
	}
	for _, campaign := range c.Campaigns {
		if campaign.GetId() == req.Msg.GetId() {
			return connect.NewResponse(&corev1.GetCampaignResponse{Campaign: proto.CloneOf(campaign)}), nil
		}
	}
	return nil, reason.Errorf(reason.NotFound, "campaign not found")
}

// ListCampaigns implements CampaignService (campaign:read): it returns
// Campaigns, paged.
func (c *Core) ListCampaigns(_ context.Context, req *connect.Request[corev1.ListCampaignsRequest]) (*connect.Response[corev1.ListCampaignsResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "campaign:read"); err != nil {
		return nil, err
	}
	items, page, err := pageOf(c.Campaigns, req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListCampaignsResponse{Campaigns: items, Page: page}), nil
}
