package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func testSchedule(status corev1.ScheduleStatus) *corev1.Schedule {
	return &corev1.Schedule{
		Id: "sch_1", DomainId: "dom_1", Kind: corev1.ScheduleKind_SCHEDULE_KIND_RECIPIENT_TZ, Timezone: "Europe/Berlin",
		LocalRunTime: "2026-12-20T09:00:00", Status: status, NextRunTime: timestamppb.New(fixedTime),
		Payload: &corev1.SchedulePayload{
			From: "news@example.com", Subject: "Hi", Text: "Hello", Tags: []string{"promo"},
			Recipients: []*corev1.ScheduleRecipient{{Email: "ada@example.org", Timezone: "Asia/Tokyo"}},
		},
		LastRunOutcome: corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_PARTIAL, LastRunReason: "SUPPRESSED", LastRunTime: timestamppb.New(fixedTime),
		RunCount: 2, CreateTime: timestamppb.New(fixedTime),
		Slots: []*corev1.ScheduleSlot{{Timezone: "Asia/Tokyo", DueTime: timestamppb.New(fixedTime)}},
	}
}

func (f *fakeCore) CreateSchedule(_ context.Context, r *connect.Request[corev1.CreateScheduleRequest]) (*connect.Response[corev1.CreateScheduleResponse], error) {
	if err := f.record("CreateSchedule", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateScheduleResponse{Schedule: testSchedule(corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE)}), nil
}

func (f *fakeCore) GetSchedule(_ context.Context, r *connect.Request[corev1.GetScheduleRequest]) (*connect.Response[corev1.GetScheduleResponse], error) {
	if err := f.record("GetSchedule", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetScheduleResponse{Schedule: testSchedule(corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE)}), nil
}

func (f *fakeCore) ListSchedules(_ context.Context, r *connect.Request[corev1.ListSchedulesRequest]) (*connect.Response[corev1.ListSchedulesResponse], error) {
	if err := f.record("ListSchedules", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListSchedulesResponse{
		Schedules: []*corev1.Schedule{testSchedule(corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE)}, Page: f.page(),
	}), nil
}

func (f *fakeCore) PauseSchedule(_ context.Context, r *connect.Request[corev1.PauseScheduleRequest]) (*connect.Response[corev1.PauseScheduleResponse], error) {
	if err := f.record("PauseSchedule", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PauseScheduleResponse{Schedule: testSchedule(corev1.ScheduleStatus_SCHEDULE_STATUS_PAUSED)}), nil
}

func (f *fakeCore) ResumeSchedule(_ context.Context, r *connect.Request[corev1.ResumeScheduleRequest]) (*connect.Response[corev1.ResumeScheduleResponse], error) {
	if err := f.record("ResumeSchedule", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ResumeScheduleResponse{Schedule: testSchedule(corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE)}), nil
}

func (f *fakeCore) CancelSchedule(_ context.Context, r *connect.Request[corev1.CancelScheduleRequest]) (*connect.Response[corev1.CancelScheduleResponse], error) {
	if err := f.record("CancelSchedule", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CancelScheduleResponse{Schedule: testSchedule(corev1.ScheduleStatus_SCHEDULE_STATUS_CANCELED)}), nil
}
