package rpc

import (
	"context"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/campaign"
	"github.com/meghrazchi/concord/internal/core/model"
)

// CampaignUseCases is what the CampaignService handler needs (implemented by
// *campaign.Service). The use case checks the scopes of each call.
type CampaignUseCases interface {
	// Create stores a draft.
	Create(ctx context.Context, p model.Principal, in campaign.CreateInput) (model.Campaign, error)
	// Update edits a draft.
	Update(ctx context.Context, p model.Principal, in campaign.UpdateInput) (model.Campaign, error)
	// Get returns one campaign.
	Get(ctx context.Context, p model.Principal, id string) (model.Campaign, error)
	// List returns a page of campaigns.
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.Campaign], error)
	// Schedule sends a draft at sendTime (zero: now).
	Schedule(ctx context.Context, p model.Principal, id string, sendTime time.Time) (model.Campaign, error)
	// Pause, Resume and Cancel change the status.
	Pause(ctx context.Context, p model.Principal, id string) (model.Campaign, error)
	Resume(ctx context.Context, p model.Principal, id string) (model.Campaign, error)
	Cancel(ctx context.Context, p model.Principal, id string) (model.Campaign, error)
}

// CampaignHandler implements corev1connect.CampaignServiceHandler.
type CampaignHandler struct {
	uc  CampaignUseCases
	log *slog.Logger
}

var _ corev1connect.CampaignServiceHandler = (*CampaignHandler)(nil)

// NewCampaignHandler returns the handler (log may be nil).
func NewCampaignHandler(uc CampaignUseCases, log *slog.Logger) *CampaignHandler {
	return &CampaignHandler{uc: uc, log: orDiscard(log)}
}

// authenticate returns the caller; the use case checks its scopes.
func (h *CampaignHandler) authenticate(ctx context.Context, proc string) (model.Principal, error) {
	principal, err := RequirePrincipal(ctx)
	if err != nil {
		return model.Principal{}, identFail(ctx, h.log, proc, err)
	}
	return principal, nil
}

// CreateCampaign stores a draft (campaign:write or campaign:draft).
func (h *CampaignHandler) CreateCampaign(ctx context.Context, req *connect.Request[corev1.CreateCampaignRequest]) (*connect.Response[corev1.CreateCampaignResponse], error) {
	const proc = corev1connect.CampaignServiceCreateCampaignProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	msg := req.Msg
	created, err := h.uc.Create(ctx, principal, campaign.CreateInput{
		Name: msg.GetName(), DomainID: msg.GetDomainId(), AudienceID: msg.GetAudienceId(), TemplateSlug: msg.GetTemplateSlug(),
		From: msg.GetFrom(), Variables: msg.GetVariables().AsMap(), IdempotencyKey: msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateCampaignResponse{Campaign: campaignToProto(&created)}), nil
}

// GetCampaign returns a campaign (campaign:read).
func (h *CampaignHandler) GetCampaign(ctx context.Context, req *connect.Request[corev1.GetCampaignRequest]) (*connect.Response[corev1.GetCampaignResponse], error) {
	const proc = corev1connect.CampaignServiceGetCampaignProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	found, err := h.uc.Get(ctx, principal, req.Msg.GetId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetCampaignResponse{Campaign: campaignToProto(&found)}), nil
}

// ListCampaigns lists campaigns, newest first (campaign:read).
func (h *CampaignHandler) ListCampaigns(ctx context.Context, req *connect.Request[corev1.ListCampaignsRequest]) (*connect.Response[corev1.ListCampaignsResponse], error) {
	const proc = corev1connect.CampaignServiceListCampaignsProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	page, err := h.uc.List(ctx, principal, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.Campaign, len(page.Items))
	for i := range page.Items {
		out[i] = campaignToProto(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListCampaignsResponse{Campaigns: out, Page: identPageResponse(page.NextCursor)}), nil
}

// UpdateCampaign edits a draft (campaign:write or campaign:draft).
func (h *CampaignHandler) UpdateCampaign(ctx context.Context, req *connect.Request[corev1.UpdateCampaignRequest]) (*connect.Response[corev1.UpdateCampaignResponse], error) {
	const proc = corev1connect.CampaignServiceUpdateCampaignProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	msg := req.Msg
	input := campaign.UpdateInput{
		ID: msg.GetId(), Name: msg.GetName(), DomainID: msg.GetDomainId(), AudienceID: msg.GetAudienceId(),
		TemplateSlug: msg.GetTemplateSlug(), From: msg.GetFrom(),
	}
	if msg.GetVariables() != nil {
		input.Variables = msg.GetVariables().AsMap()
	}
	updated, err := h.uc.Update(ctx, principal, input)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpdateCampaignResponse{Campaign: campaignToProto(&updated)}), nil
}

// ScheduleCampaign sends a draft (campaign:write and send:mkt).
func (h *CampaignHandler) ScheduleCampaign(ctx context.Context, req *connect.Request[corev1.ScheduleCampaignRequest]) (*connect.Response[corev1.ScheduleCampaignResponse], error) {
	const proc = corev1connect.CampaignServiceScheduleCampaignProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	var sendTime time.Time
	if req.Msg.GetSendTime() != nil {
		sendTime = req.Msg.GetSendTime().AsTime()
	}
	scheduled, err := h.uc.Schedule(ctx, principal, req.Msg.GetId(), sendTime)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ScheduleCampaignResponse{Campaign: campaignToProto(&scheduled)}), nil
}

type campaignChange func(ctx context.Context, p model.Principal, id string) (model.Campaign, error)

func (h *CampaignHandler) change(ctx context.Context, proc string, apply campaignChange, id string) (*corev1.Campaign, error) {
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	changed, err := apply(ctx, principal, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return campaignToProto(&changed), nil
}

// PauseCampaign holds a campaign back (campaign:write and send:mkt).
func (h *CampaignHandler) PauseCampaign(ctx context.Context, req *connect.Request[corev1.PauseCampaignRequest]) (*connect.Response[corev1.PauseCampaignResponse], error) {
	changed, err := h.change(ctx, corev1connect.CampaignServicePauseCampaignProcedure, h.uc.Pause, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PauseCampaignResponse{Campaign: changed}), nil
}

// ResumeCampaign continues a paused campaign (campaign:write and send:mkt).
func (h *CampaignHandler) ResumeCampaign(ctx context.Context, req *connect.Request[corev1.ResumeCampaignRequest]) (*connect.Response[corev1.ResumeCampaignResponse], error) {
	changed, err := h.change(ctx, corev1connect.CampaignServiceResumeCampaignProcedure, h.uc.Resume, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ResumeCampaignResponse{Campaign: changed}), nil
}

// CancelCampaign ends a campaign (campaign:write and send:mkt).
func (h *CampaignHandler) CancelCampaign(ctx context.Context, req *connect.Request[corev1.CancelCampaignRequest]) (*connect.Response[corev1.CancelCampaignResponse], error) {
	changed, err := h.change(ctx, corev1connect.CampaignServiceCancelCampaignProcedure, h.uc.Cancel, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CancelCampaignResponse{Campaign: changed}), nil
}

var campaignStatusToProto = map[model.CampaignStatus]corev1.CampaignStatus{
	model.CampaignDraft:      corev1.CampaignStatus_CAMPAIGN_STATUS_DRAFT,
	model.CampaignScheduled:  corev1.CampaignStatus_CAMPAIGN_STATUS_SCHEDULED,
	model.CampaignFanningOut: corev1.CampaignStatus_CAMPAIGN_STATUS_FANNING_OUT,
	model.CampaignPaused:     corev1.CampaignStatus_CAMPAIGN_STATUS_PAUSED,
	model.CampaignCompleted:  corev1.CampaignStatus_CAMPAIGN_STATUS_COMPLETED,
	model.CampaignCanceled:   corev1.CampaignStatus_CAMPAIGN_STATUS_CANCELED,
	model.CampaignFailed:     corev1.CampaignStatus_CAMPAIGN_STATUS_FAILED,
}

func campaignToProto(stored *model.Campaign) *corev1.Campaign {
	variables, err := structpb.NewStruct(stored.Variables)
	if err != nil {
		variables = &structpb.Struct{}
	}
	return &corev1.Campaign{
		Id: string(stored.ID), Name: stored.Name, DomainId: string(stored.DomainID), AudienceId: string(stored.AudienceID),
		TemplateSlug: stored.TemplateSlug, From: stored.From, Variables: variables, Status: campaignStatusToProto[stored.Status],
		FailureReason: stored.FailureReason, ScheduleId: string(stored.ScheduleID),
		Counts: &corev1.CampaignCounts{
			Total: stored.Counts.Total, Sent: stored.Counts.Sent, Suppressed: stored.Counts.Suppressed, Skipped: stored.Counts.Skipped,
		},
		ScheduledTime: identTimestamp(stored.ScheduledAt), StartTime: identTimestamp(stored.StartedAt), CompleteTime: identTimestamp(stored.CompletedAt),
		CreateTime: identTimestamp(stored.CreatedAt), UpdateTime: identTimestamp(stored.UpdatedAt),
	}
}
