package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/model"
)

// ReportsService is the service principal allowed to call
// FeedbackIngestService (the report mailbox and concordctl
// deliverability import-report, authenticated with CONCORD_REPORTS_TOKEN).
const ReportsService = "concord-reports"

// FeedbackIngestReadMaxBytes bounds one IngestReport request: a report of
// at most report.MaxRawBytes plus the recipient and framing.
const FeedbackIngestReadMaxBytes = 10<<20 + 64<<10

// FeedbackUseCases is what the feedback handlers need (implemented by
// *feedback.Service).
type FeedbackUseCases interface {
	// DMARCSummary returns a domain's DMARC summary.
	DMARCSummary(ctx context.Context, p model.Principal, domainID model.DomainID, days int) (feedback.DMARCSummary, error)
	// TLSSummary returns a domain's TLS report summary.
	TLSSummary(ctx context.Context, p model.Principal, domainID model.DomainID, days int) (feedback.TLSSummary, error)
	// Ingest stores one report.
	Ingest(ctx context.Context, recipient string, raw []byte) (feedback.Result, error)
}

// FeedbackHandler implements corev1connect.FeedbackServiceHandler (tenant)
// and corev1connect.FeedbackIngestServiceHandler (the reports service
// principal only; mounted behind its own service interceptor).
type FeedbackHandler struct {
	uc  FeedbackUseCases
	log *slog.Logger
}

var (
	_ corev1connect.FeedbackServiceHandler       = (*FeedbackHandler)(nil)
	_ corev1connect.FeedbackIngestServiceHandler = (*FeedbackHandler)(nil)
)

// NewFeedbackHandler returns the feedback handlers (log may be nil).
func NewFeedbackHandler(uc FeedbackUseCases, log *slog.Logger) *FeedbackHandler {
	return &FeedbackHandler{uc: uc, log: orDiscard(log)}
}

func dmarcCounts(r model.DMARCRow) *corev1.DMARCCounts {
	return &corev1.DMARCCounts{
		Messages: r.Messages, DkimPass: r.DKIMPass, SpfPass: r.SPFPass, DmarcPass: r.DMARCPass, DmarcFail: r.Failed(),
		DispositionNone: r.None, DispositionQuarantine: r.Quarantine, DispositionReject: r.Reject,
	}
}

// GetDMARCSummary returns a domain's DMARC summary (analytics:read).
func (h *FeedbackHandler) GetDMARCSummary(ctx context.Context, req *connect.Request[corev1.GetDMARCSummaryRequest]) (*connect.Response[corev1.GetDMARCSummaryResponse], error) {
	const proc = corev1connect.FeedbackServiceGetDMARCSummaryProcedure
	p, err := RequirePrincipal(ctx, model.ScopeAnalyticsRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	s, err := h.uc.DMARCSummary(ctx, p, model.DomainID(req.Msg.GetDomainId()), int(req.Msg.GetDays()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.GetDMARCSummaryResponse{
		DomainName: s.DomainName, Days: make([]*corev1.DMARCDay, len(s.Days)), Total: dmarcCounts(s.Total),
		Reports: s.Reports, Reporters: s.Reporters,
	}
	for i := range s.Days {
		d := &s.Days[i]
		day := &corev1.DMARCDay{Day: timestamppb.New(d.Day), Total: dmarcCounts(d.Total), Sources: make([]*corev1.DMARCSource, len(d.Sources))}
		for j, src := range d.Sources {
			day.Sources[j] = &corev1.DMARCSource{SourceIp: src.Row.SourceIP.String(), Counts: dmarcCounts(src.Row), PlatformIp: src.Platform}
		}
		out.Days[i] = day
	}
	return connect.NewResponse(out), nil
}

// GetTLSReportSummary returns a domain's TLS report summary
// (analytics:read).
func (h *FeedbackHandler) GetTLSReportSummary(ctx context.Context, req *connect.Request[corev1.GetTLSReportSummaryRequest]) (*connect.Response[corev1.GetTLSReportSummaryResponse], error) {
	const proc = corev1connect.FeedbackServiceGetTLSReportSummaryProcedure
	p, err := RequirePrincipal(ctx, model.ScopeAnalyticsRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	s, err := h.uc.TLSSummary(ctx, p, model.DomainID(req.Msg.GetDomainId()), int(req.Msg.GetDays()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.GetTLSReportSummaryResponse{
		DomainName: s.DomainName, Days: make([]*corev1.TLSReportDay, len(s.Days)),
		SuccessfulSessions: s.Successful, FailedSessions: s.Failed, Reports: s.Reports, Reporters: s.Reporters,
	}
	for i, d := range s.Days {
		day := &corev1.TLSReportDay{
			Day: timestamppb.New(d.Day), SuccessfulSessions: d.Successful, FailedSessions: d.Failed,
			Results: make([]*corev1.TLSResultCount, len(d.Results)),
		}
		for j, r := range d.Results {
			day.Results[j] = &corev1.TLSResultCount{PolicyType: r.PolicyType, ResultType: r.ResultType, Sessions: r.Sessions}
		}
		out.Days[i] = day
	}
	return connect.NewResponse(out), nil
}

// ingestOutcomes maps the outcomes to the contract.
var ingestOutcomes = map[model.FeedbackIngest]corev1.IngestOutcome{
	model.IngestStored:    corev1.IngestOutcome_INGEST_OUTCOME_STORED,
	model.IngestDuplicate: corev1.IngestOutcome_INGEST_OUTCOME_DUPLICATE,
	model.IngestDropped:   corev1.IngestOutcome_INGEST_OUTCOME_DROPPED,
}

// IngestReport stores one report for the reports service principal.
func (h *FeedbackHandler) IngestReport(ctx context.Context, req *connect.Request[corev1.IngestReportRequest]) (*connect.Response[corev1.IngestReportResponse], error) {
	const proc = corev1connect.FeedbackIngestServiceIngestReportProcedure
	svc, err := RequireServicePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if svc.Name != ReportsService {
		return nil, identFail(ctx, h.log, proc, model.ErrPermissionDenied)
	}
	res, err := h.uc.Ingest(ctx, req.Msg.GetRecipient(), req.Msg.GetData())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.IngestReportResponse{Outcome: ingestOutcomes[res.Outcome], Kind: string(res.Kind)}), nil
}
