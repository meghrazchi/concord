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

// ScheduleCreates returns copies of the recorded CreateSchedule requests.
func (c *Core) ScheduleCreates() []*corev1.CreateScheduleRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*corev1.CreateScheduleRequest, 0, len(c.scheduleCreates))
	for _, req := range c.scheduleCreates {
		out = append(out, proto.CloneOf(req))
	}
	return out
}

// CreateSchedule implements ScheduleService (send:tx): it requires an
// idempotency key and an existing domain, and answers an active schedule.
func (c *Core) CreateSchedule(_ context.Context, req *connect.Request[corev1.CreateScheduleRequest]) (*connect.Response[corev1.CreateScheduleResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "send:tx"); err != nil {
		return nil, err
	}
	if req.Msg.GetIdempotencyKey() == "" {
		return nil, reason.Errorf(reason.InvalidArgument, "idempotency_key is required")
	}
	if _, err := c.domain(req.Msg.GetDomainId()); err != nil {
		return nil, err
	}
	c.scheduleCreates = append(c.scheduleCreates, proto.CloneOf(req.Msg))
	sched := &corev1.Schedule{
		Id: "sch_" + strconv.Itoa(len(c.scheduleCreates)), DomainId: req.Msg.GetDomainId(), Kind: req.Msg.GetKind(),
		CronExpr: req.Msg.GetCronExpr(), Timezone: req.Msg.GetTimezone(), LocalRunTime: req.Msg.GetLocalRunTime(),
		Status: corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE, NextRunTime: req.Msg.GetRunTime(),
		Payload: proto.CloneOf(req.Msg.GetPayload()), CreateTime: timestamppb.New(mustTime()),
	}
	if sched.GetTimezone() == "" {
		sched.Timezone = "UTC"
	}
	c.Schedules = append([]*corev1.Schedule{sched}, c.Schedules...)
	return connect.NewResponse(&corev1.CreateScheduleResponse{Schedule: proto.CloneOf(sched)}), nil
}

// ListSchedules implements ScheduleService (send:read): it returns
// Schedules, paged.
func (c *Core) ListSchedules(_ context.Context, req *connect.Request[corev1.ListSchedulesRequest]) (*connect.Response[corev1.ListSchedulesResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "send:read"); err != nil {
		return nil, err
	}
	items, page, err := pageOf(c.Schedules, req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListSchedulesResponse{Schedules: items, Page: page}), nil
}

// CancelSchedule implements ScheduleService (send:tx): it cancels the
// schedule and is idempotent; an unknown ID is NOT_FOUND.
func (c *Core) CancelSchedule(_ context.Context, req *connect.Request[corev1.CancelScheduleRequest]) (*connect.Response[corev1.CancelScheduleResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "send:tx"); err != nil {
		return nil, err
	}
	for _, sched := range c.Schedules {
		if sched.GetId() == req.Msg.GetId() {
			sched.Status = corev1.ScheduleStatus_SCHEDULE_STATUS_CANCELED
			return connect.NewResponse(&corev1.CancelScheduleResponse{Schedule: proto.CloneOf(sched)}), nil
		}
	}
	return nil, reason.Errorf(reason.NotFound, "no such schedule")
}
