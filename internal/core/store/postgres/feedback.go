//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// reportHeader validates a header for orgID and returns its insert
// parameters.
func reportHeader(orgID model.OrgID, report *model.FeedbackReport, rows int) (storedb.InsertFeedbackReportParams, error) {
	if err := report.Validate(); err != nil {
		return storedb.InsertFeedbackReportParams{}, err
	}
	if rows > model.MaxReportRows {
		return storedb.InsertFeedbackReportParams{}, model.Invalid("rows", "too many rows")
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return storedb.InsertFeedbackReportParams{}, err
	}
	dom, err := fromModel(report.DomainID.UUID())
	if err != nil {
		return storedb.InsertFeedbackReportParams{}, err
	}
	return storedb.InsertFeedbackReportParams{
		ID: uuid.UUID(report.ID), OrgID: org, DomainID: dom, Kind: string(report.Kind), ReportID: report.ReportID,
		Reporter: report.Reporter, BeginAt: report.Begin.UTC(), EndAt: report.End.UTC(),
		Day: pgDate(model.Day(report.Begin)), ReceivedAt: report.ReceivedAt.UTC(),
	}, nil
}

func pgDate(t time.Time) pgtype.Date { return pgtype.Date{Time: t, Valid: true} }

// PutDMARCReport implements ports.FeedbackStore: the header and every row
// in one transaction (a savepoint inside InTenantTx).
func (v *view) PutDMARCReport(ctx context.Context, orgID model.OrgID, r model.FeedbackReport, rows []model.DMARCRow) error {
	if r.Kind != model.ReportDMARC {
		return model.Invalid("kind", "must be dmarc")
	}
	header, err := reportHeader(orgID, &r, len(rows))
	if err != nil {
		return err
	}
	params := storedb.InsertDMARCRowsParams{
		OrgID: header.OrgID, ReportID: header.ID, DomainID: header.DomainID, Day: header.Day,
		SourceIps: make([]string, len(rows)), Messages: make([]int64, len(rows)), DkimPass: make([]int64, len(rows)),
		SpfPass: make([]int64, len(rows)), DmarcPass: make([]int64, len(rows)), DispositionNone: make([]int64, len(rows)),
		DispositionQuarantine: make([]int64, len(rows)), DispositionReject: make([]int64, len(rows)),
	}
	for i := range rows {
		row := &rows[i]
		if err := row.Validate(); err != nil {
			return err
		}
		params.SourceIps[i] = row.SourceIP.Unmap().String()
		params.Messages[i], params.DkimPass[i], params.SpfPass[i], params.DmarcPass[i] = row.Messages, row.DKIMPass, row.SPFPass, row.DMARCPass
		params.DispositionNone[i], params.DispositionQuarantine[i], params.DispositionReject[i] = row.None, row.Quarantine, row.Reject
	}
	return v.tenantCall(ctx, "put dmarc report", orgID, true, func(q *storedb.Queries) error {
		if err := q.InsertFeedbackReport(ctx, header); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		return q.InsertDMARCRows(ctx, params)
	})
}

// PutTLSReport implements ports.FeedbackStore.
func (v *view) PutTLSReport(ctx context.Context, orgID model.OrgID, r model.FeedbackReport, rows []model.TLSRow) error {
	if r.Kind != model.ReportTLSRPT {
		return model.Invalid("kind", "must be tlsrpt")
	}
	header, err := reportHeader(orgID, &r, len(rows))
	if err != nil {
		return err
	}
	params := storedb.InsertTLSRowsParams{
		OrgID: header.OrgID, ReportID: header.ID, DomainID: header.DomainID, Day: header.Day,
		PolicyTypes: make([]string, len(rows)), ResultTypes: make([]string, len(rows)), Sessions: make([]int64, len(rows)),
	}
	for i := range rows {
		row := &rows[i]
		if err := row.Validate(); err != nil {
			return err
		}
		params.PolicyTypes[i], params.ResultTypes[i], params.Sessions[i] = row.PolicyType, row.ResultType, row.Sessions
	}
	return v.tenantCall(ctx, "put tls report", orgID, true, func(q *storedb.Queries) error {
		if err := q.InsertFeedbackReport(ctx, header); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		return q.InsertTLSRows(ctx, params)
	})
}

// CountFeedbackReports implements ports.FeedbackStore.
func (v *view) CountFeedbackReports(ctx context.Context, orgID model.OrgID, domainID model.DomainID, since time.Time) (int, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return 0, err
	}
	dom, err := fromModel(domainID.UUID())
	if err != nil {
		return 0, err
	}
	var n int64
	err = v.tenantCall(ctx, "count feedback reports", orgID, false, func(q *storedb.Queries) error {
		n, err = q.CountFeedbackReports(ctx, storedb.CountFeedbackReportsParams{OrgID: org, DomainID: dom, Since: since.UTC()})
		return err
	})
	return int(n), err
}

// feedbackParams validates q and returns its organization, domain and day
// range arguments.
func feedbackParams(orgID model.OrgID, q *model.FeedbackQuery) (org, dom uuid.UUID, from, to pgtype.Date, err error) {
	if verr := q.Validate(); verr != nil {
		return org, dom, from, to, fmt.Errorf("postgres: feedback query: %w", verr)
	}
	if org, err = orgParam(orgID); err != nil {
		return org, dom, from, to, err
	}
	if dom, err = fromModel(q.DomainID.UUID()); err != nil {
		return org, dom, from, to, err
	}
	return org, dom, pgDate(q.From), pgDate(q.To), nil
}

// FeedbackStats implements ports.FeedbackStore.
func (v *view) FeedbackStats(ctx context.Context, orgID model.OrgID, kind model.ReportKind, q model.FeedbackQuery, maxReporters int) (int64, []string, error) {
	org, dom, from, until, err := feedbackParams(orgID, &q)
	if err != nil {
		return 0, nil, err
	}
	var n int64
	reporters := []string{}
	err = v.tenantCall(ctx, "feedback stats", orgID, false, func(qs *storedb.Queries) error {
		if n, err = qs.CountFeedbackReportsInRange(ctx, storedb.CountFeedbackReportsInRangeParams{
			OrgID: org, DomainID: dom, Kind: string(kind), FromDay: from, ToDay: until,
		}); err != nil {
			return err
		}
		if maxReporters <= 0 {
			return nil
		}
		reporters, err = qs.ListFeedbackReporters(ctx, storedb.ListFeedbackReportersParams{
			OrgID: org, DomainID: dom, Kind: string(kind), FromDay: from, ToDay: until, RowLimit: int64(maxReporters),
		})
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	return n, reporters, nil
}

// DMARCDays implements ports.FeedbackStore.
func (v *view) DMARCDays(ctx context.Context, orgID model.OrgID, q model.FeedbackQuery) ([]model.DMARCRow, error) {
	org, dom, from, to, err := feedbackParams(orgID, &q)
	if err != nil {
		return nil, err
	}
	var rows []storedb.ListDMARCDaysRow
	err = v.tenantCall(ctx, "list dmarc days", orgID, false, func(qs *storedb.Queries) error {
		rows, err = qs.ListDMARCDays(ctx, storedb.ListDMARCDaysParams{
			OrgID: org, DomainID: dom, FromDay: from, ToDay: to, RowLimit: int64(q.Limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.DMARCRow, len(rows))
	for i := range rows {
		r := &rows[i]
		out[i] = model.DMARCRow{
			Day: model.Day(r.Day.Time), Messages: r.Messages, DKIMPass: r.DkimPass, SPFPass: r.SpfPass,
			DMARCPass: r.DmarcPass, None: r.DispositionNone, Quarantine: r.DispositionQuarantine, Reject: r.DispositionReject,
		}
	}
	return out, nil
}

// DMARCSources implements ports.FeedbackStore.
func (v *view) DMARCSources(ctx context.Context, orgID model.OrgID, query model.FeedbackQuery, perDay int) ([]model.DMARCRow, error) {
	org, dom, from, to, err := feedbackParams(orgID, &query)
	if err != nil {
		return nil, err
	}
	if perDay < 1 {
		return nil, model.Invalid("per_day", "must be positive")
	}
	var rows []storedb.ListDMARCSourcesRow
	err = v.tenantCall(ctx, "list dmarc sources", orgID, false, func(qs *storedb.Queries) error {
		rows, err = qs.ListDMARCSources(ctx, storedb.ListDMARCSourcesParams{
			OrgID: org, DomainID: dom, FromDay: from, ToDay: to, PerDay: int64(perDay), RowLimit: int64(query.Limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.DMARCRow, len(rows))
	for i := range rows {
		r := &rows[i]
		ip, err := netip.ParseAddr(r.Ip)
		if err != nil {
			return nil, fmt.Errorf("postgres: dmarc source ip: %w", errInternal)
		}
		out[i] = model.DMARCRow{
			Day: model.Day(r.Day.Time), SourceIP: ip, Messages: r.Messages, DKIMPass: r.DkimPass, SPFPass: r.SpfPass,
			DMARCPass: r.DmarcPass, None: r.DispositionNone, Quarantine: r.DispositionQuarantine, Reject: r.DispositionReject,
		}
	}
	return out, nil
}

// TLSResults implements ports.FeedbackStore.
func (v *view) TLSResults(ctx context.Context, orgID model.OrgID, q model.FeedbackQuery) ([]model.TLSRow, error) {
	org, dom, from, to, err := feedbackParams(orgID, &q)
	if err != nil {
		return nil, err
	}
	var rows []storedb.ListTLSResultsRow
	err = v.tenantCall(ctx, "list tls results", orgID, false, func(qs *storedb.Queries) error {
		rows, err = qs.ListTLSResults(ctx, storedb.ListTLSResultsParams{
			OrgID: org, DomainID: dom, FromDay: from, ToDay: to, RowLimit: int64(q.Limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.TLSRow, len(rows))
	for i := range rows {
		r := &rows[i]
		out[i] = model.TLSRow{Day: model.Day(r.Day.Time), PolicyType: r.PolicyType, ResultType: r.ResultType, Sessions: r.Sessions}
	}
	return out, nil
}

// PurgeFeedbackReports implements ports.FeedbackStore through the SECURITY
// DEFINER concord_purge_feedback_reports (00021).
func (v *view) PurgeFeedbackReports(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit <= 0 || limit > ports.MaxFeedbackPurgeBatch {
		return 0, model.Invalid("limit", "must be between 1 and 10000")
	}
	if err := requireTime("before", before); err != nil {
		return 0, err
	}
	var n int64
	err := v.platformCall(ctx, "purge feedback reports", true, func(q *storedb.Queries) error {
		var err error
		n, err = q.PurgeFeedbackReports(ctx, storedb.PurgeFeedbackReportsParams{
			BeforeDay: pgDate(model.Day(before)), RowLimit: int64(limit),
		})
		return err
	})
	return int(n), err
}
