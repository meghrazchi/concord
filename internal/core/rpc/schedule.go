package rpc

import (
	"context"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/schedule"
)

// SchedulerService is the service principal allowed to call
// SchedulerService (concord-scheduler, authenticated with
// CONCORD_SCHEDULER_TOKEN).
const SchedulerService = "concord-scheduler"

// localTimeLayout is the wire form of a local date and time without offset.
const localTimeLayout = "2006-01-02T15:04:05"

// ScheduleUseCases is what the tenant ScheduleService handler needs
// (implemented by *schedule.Service).
type ScheduleUseCases interface {
	// Create stores a schedule.
	Create(ctx context.Context, p model.Principal, in schedule.CreateInput) (model.Schedule, error)
	// Get returns one schedule.
	Get(ctx context.Context, p model.Principal, id string) (model.Schedule, error)
	// Slots returns the time-zone slots of a schedule.
	Slots(ctx context.Context, p model.Principal, id string) ([]model.ScheduleSlot, error)
	// List returns a page of schedules.
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.Schedule], error)
	// Pause, Resume and Cancel change the status.
	Pause(ctx context.Context, p model.Principal, id string) (model.Schedule, error)
	Resume(ctx context.Context, p model.Principal, id string) (model.Schedule, error)
	Cancel(ctx context.Context, p model.Principal, id string) (model.Schedule, error)
}

// SchedulerUseCases is what the scheduler-only handler needs (implemented by
// *schedule.Service).
type SchedulerUseCases interface {
	// ClaimDue leases due schedules.
	ClaimDue(ctx context.Context, limit int) ([]model.ScheduleClaim, error)
	// Renew extends a lease.
	Renew(ctx context.Context, orgID model.OrgID, scheduleID string, epoch int64) (time.Time, error)
	// Execute runs a claim.
	Execute(ctx context.Context, orgID model.OrgID, scheduleID string, epoch int64) (schedule.RunResult, error)
}

// ScheduleHandler implements corev1connect.ScheduleServiceHandler and
// corev1connect.SchedulerServiceHandler.
type ScheduleHandler struct {
	tenant    ScheduleUseCases
	scheduler SchedulerUseCases
	log       *slog.Logger
}

var (
	_ corev1connect.ScheduleServiceHandler  = (*ScheduleHandler)(nil)
	_ corev1connect.SchedulerServiceHandler = (*ScheduleHandler)(nil)
)

// NewScheduleHandler returns the handler of both schedule services (log may
// be nil).
func NewScheduleHandler(tenant ScheduleUseCases, scheduler SchedulerUseCases, log *slog.Logger) *ScheduleHandler {
	return &ScheduleHandler{tenant: tenant, scheduler: scheduler, log: orDiscard(log)}
}

// CreateSchedule stores a schedule (send:tx).
func (h *ScheduleHandler) CreateSchedule(ctx context.Context, req *connect.Request[corev1.CreateScheduleRequest]) (*connect.Response[corev1.CreateScheduleResponse], error) {
	const proc = corev1connect.ScheduleServiceCreateScheduleProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeSendTx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	input, err := scheduleInput(req.Msg)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	created, err := h.tenant.Create(ctx, principal, input)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateScheduleResponse{Schedule: scheduleToProto(&created, nil)}), nil
}

// GetSchedule returns a schedule with its slots (send:read).
func (h *ScheduleHandler) GetSchedule(ctx context.Context, req *connect.Request[corev1.GetScheduleRequest]) (*connect.Response[corev1.GetScheduleResponse], error) {
	const proc = corev1connect.ScheduleServiceGetScheduleProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeSendRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	found, err := h.tenant.Get(ctx, principal, req.Msg.GetId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	slots, err := h.tenant.Slots(ctx, principal, req.Msg.GetId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetScheduleResponse{Schedule: scheduleToProto(&found, slots)}), nil
}

// ListSchedules lists schedules, newest first (send:read).
func (h *ScheduleHandler) ListSchedules(ctx context.Context, req *connect.Request[corev1.ListSchedulesRequest]) (*connect.Response[corev1.ListSchedulesResponse], error) {
	const proc = corev1connect.ScheduleServiceListSchedulesProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeSendRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.tenant.List(ctx, principal, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.Schedule, len(page.Items))
	for i := range page.Items {
		out[i] = scheduleToProto(&page.Items[i], nil)
	}
	return connect.NewResponse(&corev1.ListSchedulesResponse{Schedules: out, Page: identPageResponse(page.NextCursor)}), nil
}

// PauseSchedule pauses a schedule (send:tx).
func (h *ScheduleHandler) PauseSchedule(ctx context.Context, req *connect.Request[corev1.PauseScheduleRequest]) (*connect.Response[corev1.PauseScheduleResponse], error) {
	const proc = corev1connect.ScheduleServicePauseScheduleProcedure
	changed, err := h.change(ctx, proc, h.tenant.Pause, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PauseScheduleResponse{Schedule: changed}), nil
}

// ResumeSchedule resumes a paused schedule (send:tx).
func (h *ScheduleHandler) ResumeSchedule(ctx context.Context, req *connect.Request[corev1.ResumeScheduleRequest]) (*connect.Response[corev1.ResumeScheduleResponse], error) {
	const proc = corev1connect.ScheduleServiceResumeScheduleProcedure
	changed, err := h.change(ctx, proc, h.tenant.Resume, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ResumeScheduleResponse{Schedule: changed}), nil
}

// CancelSchedule cancels a schedule (send:tx).
func (h *ScheduleHandler) CancelSchedule(ctx context.Context, req *connect.Request[corev1.CancelScheduleRequest]) (*connect.Response[corev1.CancelScheduleResponse], error) {
	const proc = corev1connect.ScheduleServiceCancelScheduleProcedure
	changed, err := h.change(ctx, proc, h.tenant.Cancel, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CancelScheduleResponse{Schedule: changed}), nil
}

type scheduleChange func(ctx context.Context, p model.Principal, id string) (model.Schedule, error)

func (h *ScheduleHandler) change(ctx context.Context, proc string, apply scheduleChange, id string) (*corev1.Schedule, error) {
	principal, err := RequirePrincipal(ctx, model.ScopeSendTx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	changed, err := apply(ctx, principal, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return scheduleToProto(&changed, nil), nil
}

// requireScheduler authenticates the caller as concord-scheduler.
func (h *ScheduleHandler) requireScheduler(ctx context.Context, proc string) error {
	svc, err := RequireServicePrincipal(ctx)
	if err != nil {
		return identFail(ctx, h.log, proc, err)
	}
	if svc.Name != SchedulerService {
		return identFail(ctx, h.log, proc, model.ErrPermissionDenied)
	}
	return nil
}

// ClaimDueSchedules leases due schedules to concord-scheduler.
func (h *ScheduleHandler) ClaimDueSchedules(ctx context.Context, req *connect.Request[corev1.ClaimDueSchedulesRequest]) (*connect.Response[corev1.ClaimDueSchedulesResponse], error) {
	const proc = corev1connect.SchedulerServiceClaimDueSchedulesProcedure
	if err := h.requireScheduler(ctx, proc); err != nil {
		return nil, err
	}
	claims, err := h.scheduler.ClaimDue(ctx, int(req.Msg.GetLimit()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.ScheduleClaim, len(claims))
	for i := range claims {
		out[i] = &corev1.ScheduleClaim{
			OrgId: string(claims[i].OrgID), ScheduleId: string(claims[i].ID), LeaseEpoch: claims[i].Epoch,
			DueTime: identTimestamp(claims[i].DueAt), LeaseUntilTime: identTimestamp(claims[i].LeaseUntil),
			Kind: scheduleKindToProto(claims[i].Kind), Attempt: int32(min(claims[i].Attempts, 1<<30)), //nolint:gosec // bounded by min
		}
	}
	return connect.NewResponse(&corev1.ClaimDueSchedulesResponse{Claims: out}), nil
}

// ExecuteScheduleRun runs a claim.
func (h *ScheduleHandler) ExecuteScheduleRun(ctx context.Context, req *connect.Request[corev1.ExecuteScheduleRunRequest]) (*connect.Response[corev1.ExecuteScheduleRunResponse], error) {
	const proc = corev1connect.SchedulerServiceExecuteScheduleRunProcedure
	if err := h.requireScheduler(ctx, proc); err != nil {
		return nil, err
	}
	orgID, err := model.ParseOrgID(req.Msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	result, err := h.scheduler.Execute(ctx, orgID, req.Msg.GetScheduleId(), req.Msg.GetLeaseEpoch())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ExecuteScheduleRunResponse{
		Outcome: scheduleOutcomeToProto(result.Outcome), Reason: result.Reason,
		SentCount: int32(min(result.Sent, 1<<30)), RefusedCount: int32(min(result.Refused, 1<<30)), //nolint:gosec // bounded by min
		Status: scheduleStatusToProto(result.Status), NextRunTime: identTimestamp(result.NextRunAt),
	}), nil
}

// RenewScheduleLease extends a lease.
func (h *ScheduleHandler) RenewScheduleLease(ctx context.Context, req *connect.Request[corev1.RenewScheduleLeaseRequest]) (*connect.Response[corev1.RenewScheduleLeaseResponse], error) {
	const proc = corev1connect.SchedulerServiceRenewScheduleLeaseProcedure
	if err := h.requireScheduler(ctx, proc); err != nil {
		return nil, err
	}
	orgID, err := model.ParseOrgID(req.Msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	until, err := h.scheduler.Renew(ctx, orgID, req.Msg.GetScheduleId(), req.Msg.GetLeaseEpoch())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RenewScheduleLeaseResponse{LeaseUntilTime: identTimestamp(until)}), nil
}

var scheduleKinds = map[corev1.ScheduleKind]model.ScheduleKind{
	corev1.ScheduleKind_SCHEDULE_KIND_ONE_OFF:      model.ScheduleOneOff,
	corev1.ScheduleKind_SCHEDULE_KIND_CRON:         model.ScheduleCron,
	corev1.ScheduleKind_SCHEDULE_KIND_RECIPIENT_TZ: model.ScheduleRecipientTZ,
}

func scheduleKindToProto(kind model.ScheduleKind) corev1.ScheduleKind {
	for wire, known := range scheduleKinds {
		if known == kind {
			return wire
		}
	}
	return corev1.ScheduleKind_SCHEDULE_KIND_UNSPECIFIED
}

var scheduleStatuses = map[model.ScheduleStatus]corev1.ScheduleStatus{
	model.ScheduleActive:    corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE,
	model.ScheduleRunning:   corev1.ScheduleStatus_SCHEDULE_STATUS_RUNNING,
	model.SchedulePaused:    corev1.ScheduleStatus_SCHEDULE_STATUS_PAUSED,
	model.ScheduleCompleted: corev1.ScheduleStatus_SCHEDULE_STATUS_COMPLETED,
	model.ScheduleCanceled:  corev1.ScheduleStatus_SCHEDULE_STATUS_CANCELED,
}

func scheduleStatusToProto(status model.ScheduleStatus) corev1.ScheduleStatus {
	return scheduleStatuses[status]
}

var scheduleOutcomes = map[model.ScheduleRunOutcome]corev1.ScheduleRunOutcome{
	model.RunSent:      corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_SENT,
	model.RunPartial:   corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_PARTIAL,
	model.RunFailed:    corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_FAILED,
	model.RunAbandoned: corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_ABANDONED,
}

func scheduleOutcomeToProto(outcome model.ScheduleRunOutcome) corev1.ScheduleRunOutcome {
	return scheduleOutcomes[outcome]
}

// scheduleInput converts and checks the wire form of a create request.
func scheduleInput(msg *corev1.CreateScheduleRequest) (schedule.CreateInput, error) {
	kind, ok := scheduleKinds[msg.GetKind()]
	if !ok {
		return schedule.CreateInput{}, model.Invalid("kind", "must be one_off, cron or recipient_tz")
	}
	input := schedule.CreateInput{
		DomainID: msg.GetDomainId(), Kind: kind, CronExpr: msg.GetCronExpr(), Timezone: msg.GetTimezone(),
		IdempotencyKey: msg.GetIdempotencyKey(),
	}
	if msg.GetRunTime() != nil {
		if err := msg.GetRunTime().CheckValid(); err != nil {
			return schedule.CreateInput{}, model.Invalid("run_time", "must be a valid timestamp")
		}
		input.RunAt = msg.GetRunTime().AsTime()
	}
	if local := msg.GetLocalRunTime(); local != "" {
		parsed, err := time.Parse(localTimeLayout, local)
		if err != nil {
			return schedule.CreateInput{}, model.Invalid("local_run_time", "must look like 2026-12-20T09:00:00, without an offset")
		}
		input.LocalRunAt = parsed
	}
	input.Payload = schedulePayloadFromProto(msg.GetPayload())
	return input, nil
}

func schedulePayloadFromProto(payload *corev1.SchedulePayload) model.SchedulePayload {
	out := model.SchedulePayload{
		From: payload.GetFrom(), Subject: payload.GetSubject(), Text: payload.GetText(), HTML: payload.GetHtml(),
		TemplateSlug: payload.GetTemplateSlug(), Tags: payload.GetTags(),
	}
	if payload != nil && payload.Tracking != nil {
		tracking := payload.GetTracking()
		out.Tracking = &tracking
	}
	if payload.GetVariables() != nil {
		out.Variables = payload.GetVariables().AsMap()
	}
	for _, recipient := range payload.GetRecipients() {
		out.Recipients = append(out.Recipients, model.ScheduleRecipient{Email: recipient.GetEmail(), Timezone: recipient.GetTimezone()})
	}
	return out
}

func scheduleToProto(sched *model.Schedule, slots []model.ScheduleSlot) *corev1.Schedule {
	out := &corev1.Schedule{
		Id: string(sched.ID), DomainId: string(sched.DomainID), Kind: scheduleKindToProto(sched.Kind), CronExpr: sched.CronExpr,
		Timezone: sched.Timezone, Status: scheduleStatusToProto(sched.Status), NextRunTime: identTimestamp(sched.NextRunAt),
		Payload: schedulePayloadToProto(&sched.Payload), RunCount: sched.RunCount, LastRunTime: identTimestamp(sched.LastRunAt),
		LastRunOutcome: scheduleOutcomeToProto(sched.LastRunOutcome), LastRunReason: sched.LastRunReason,
		CreateTime: identTimestamp(sched.CreatedAt),
	}
	if !sched.LocalRunAt.IsZero() {
		out.LocalRunTime = sched.LocalRunAt.Format(localTimeLayout)
	}
	for i := range slots {
		out.Slots = append(out.Slots, &corev1.ScheduleSlot{
			Timezone: slots[i].Timezone, DueTime: identTimestamp(slots[i].DueAt), CompleteTime: identTimestamp(slots[i].CompletedAt),
		})
	}
	return out
}

func schedulePayloadToProto(payload *model.SchedulePayload) *corev1.SchedulePayload {
	out := &corev1.SchedulePayload{
		From: payload.From, Subject: payload.Subject, Text: payload.Text, Html: payload.HTML, TemplateSlug: payload.TemplateSlug,
		Tags: payload.Tags, Tracking: payload.Tracking,
	}
	if len(payload.Variables) > 0 {
		if variables, err := structpb.NewStruct(payload.Variables); err == nil {
			out.Variables = variables
		}
	}
	for _, recipient := range payload.Recipients {
		out.Recipients = append(out.Recipients, &corev1.ScheduleRecipient{Email: recipient.Email, Timezone: recipient.Timezone})
	}
	return out
}
