package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/usage"
)

// UsageUseCases is what the usage handler needs (implemented by
// *usage.Service).
type UsageUseCases interface {
	// Get returns the principal's organization's usage.
	Get(ctx context.Context, p model.Principal, q usage.Query) (usage.Report, error)
	// PlanLimits returns the principal's organization's plan and use.
	PlanLimits(ctx context.Context, p model.Principal) (usage.PlanReport, error)
}

// UsageHandler implements corev1connect.UsageServiceHandler.
type UsageHandler struct {
	uc  UsageUseCases
	log *slog.Logger
}

var _ corev1connect.UsageServiceHandler = (*UsageHandler)(nil)

// NewUsageHandler returns the UsageService handler (log may be nil).
func NewUsageHandler(uc UsageUseCases, log *slog.Logger) *UsageHandler {
	return &UsageHandler{uc: uc, log: orDiscard(log)}
}

// GetUsage returns the daily usage of a date range (usage:read).
func (h *UsageHandler) GetUsage(ctx context.Context, req *connect.Request[corev1.GetUsageRequest]) (*connect.Response[corev1.GetUsageResponse], error) {
	const proc = corev1connect.UsageServiceGetUsageProcedure
	p, err := RequirePrincipal(ctx, model.ScopeUsageRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m := req.Msg
	report, err := h.uc.Get(ctx, p, usage.Query{
		StartDate: m.GetStartDate(), EndDate: m.GetEndDate(), Stream: identStreamFromProto(m.GetStream()),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.GetUsageResponse{
		StartDate: usage.FormatDay(report.From), EndDate: usage.FormatDay(report.To),
		Days: make([]*corev1.UsageDay, len(report.Days)), Totals: usageCounters(report.Totals),
	}
	for i := range report.Days {
		d := &report.Days[i]
		out.Days[i] = &corev1.UsageDay{
			Date: usage.FormatDay(d.Day), Stream: identStreamToProto(d.Stream), Counters: usageCounters(d.Counters),
		}
	}
	return connect.NewResponse(out), nil
}

func usageCounters(c model.UsageCounters) *corev1.UsageCounters {
	return &corev1.UsageCounters{
		Messages: c.Messages, Accepted: c.Accepted, Rejected: c.Rejected, Suppressed: c.Suppressed,
		SizeBytes: c.SizeBytes, Sent: c.Sent, Delivered: c.Delivered, Deferred: c.Deferred,
		Bounced: c.Bounced, Complained: c.Complained,
	}
}

// GetPlanLimits returns the limits of the organization's plan and the use so
// far (usage:read).
func (h *UsageHandler) GetPlanLimits(ctx context.Context, _ *connect.Request[corev1.GetPlanLimitsRequest]) (*connect.Response[corev1.GetPlanLimitsResponse], error) {
	const proc = corev1connect.UsageServiceGetPlanLimitsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeUsageRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	report, err := h.uc.PlanLimits(ctx, p)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetPlanLimitsResponse{
		Plan: report.Plan.Name,
		Limits: &corev1.PlanLimits{
			DailySends: int64(report.Plan.DailySends), Mailboxes: int64(report.Plan.Mailboxes),
			StorageBytes: report.Plan.StorageBytes, McpHourlyBudget: int64(report.Plan.MCPHourlyBudget),
			MaxBodyRetentionDays: int64(report.Plan.MaxBodyRetentionDays),
		},
		AcceptedToday: report.AcceptedToday, AcceptedMonthToDate: report.AcceptedMonthToDate,
		MailboxesUsed: int64(report.MailboxesUsed),
	}), nil
}
