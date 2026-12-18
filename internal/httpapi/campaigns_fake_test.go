package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func testCampaign(status corev1.CampaignStatus) *corev1.Campaign {
	variables, _ := structpb.NewStruct(map[string]any{"offer": "20%"})
	return &corev1.Campaign{
		Id: "cmp_1", Name: "December offer", DomainId: "dom_1", AudienceId: "aud_1", TemplateSlug: "promo", From: "news@example.com",
		Variables: variables, Status: status, Counts: &corev1.CampaignCounts{Total: 10, Sent: 7, Suppressed: 2, Skipped: 1},
		ScheduleId: "sch_1", ScheduledTime: timestamppb.New(fixedTime), CreateTime: timestamppb.New(fixedTime),
	}
}

func (f *fakeCore) CreateCampaign(_ context.Context, r *connect.Request[corev1.CreateCampaignRequest]) (*connect.Response[corev1.CreateCampaignResponse], error) {
	if err := f.record("CreateCampaign", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateCampaignResponse{Campaign: testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_DRAFT)}), nil
}

func (f *fakeCore) GetCampaign(_ context.Context, r *connect.Request[corev1.GetCampaignRequest]) (*connect.Response[corev1.GetCampaignResponse], error) {
	if err := f.record("GetCampaign", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetCampaignResponse{Campaign: testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_DRAFT)}), nil
}

func (f *fakeCore) UpdateCampaign(_ context.Context, r *connect.Request[corev1.UpdateCampaignRequest]) (*connect.Response[corev1.UpdateCampaignResponse], error) {
	if err := f.record("UpdateCampaign", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpdateCampaignResponse{Campaign: testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_DRAFT)}), nil
}

func (f *fakeCore) ScheduleCampaign(_ context.Context, r *connect.Request[corev1.ScheduleCampaignRequest]) (*connect.Response[corev1.ScheduleCampaignResponse], error) {
	if err := f.record("ScheduleCampaign", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ScheduleCampaignResponse{Campaign: testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_SCHEDULED)}), nil
}

func (f *fakeCore) PauseCampaign(_ context.Context, r *connect.Request[corev1.PauseCampaignRequest]) (*connect.Response[corev1.PauseCampaignResponse], error) {
	if err := f.record("PauseCampaign", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PauseCampaignResponse{Campaign: testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_PAUSED)}), nil
}

func (f *fakeCore) ResumeCampaign(_ context.Context, r *connect.Request[corev1.ResumeCampaignRequest]) (*connect.Response[corev1.ResumeCampaignResponse], error) {
	if err := f.record("ResumeCampaign", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ResumeCampaignResponse{Campaign: testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_FANNING_OUT)}), nil
}

func (f *fakeCore) CancelCampaign(_ context.Context, r *connect.Request[corev1.CancelCampaignRequest]) (*connect.Response[corev1.CancelCampaignResponse], error) {
	if err := f.record("CancelCampaign", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CancelCampaignResponse{Campaign: testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_CANCELED)}), nil
}

func (f *fakeCore) ListCampaigns(_ context.Context, r *connect.Request[corev1.ListCampaignsRequest]) (*connect.Response[corev1.ListCampaignsResponse], error) {
	if err := f.record("ListCampaigns", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListCampaignsResponse{
		Campaigns: []*corev1.Campaign{testCampaign(corev1.CampaignStatus_CAMPAIGN_STATUS_DRAFT)}, Page: f.page(),
	}), nil
}
