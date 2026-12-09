package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// feedbackEntry is one stored report with its rows.
type feedbackEntry struct {
	org    model.OrgID
	report model.FeedbackReport
	dmarc  []model.DMARCRow
	tls    []model.TLSRow
}

// feedbackKey is the idempotency key of a report.
type feedbackKey struct {
	org      model.OrgID
	domain   model.DomainID
	kind     model.ReportKind
	reporter string
	reportID string
}

func keyOf(org model.OrgID, r *model.FeedbackReport) feedbackKey {
	return feedbackKey{org: org, domain: r.DomainID, kind: r.Kind, reporter: r.Reporter, reportID: r.ReportID}
}

// PutDMARCReport implements ports.FeedbackStore.
func (s *view) PutDMARCReport(ctx context.Context, orgID model.OrgID, r model.FeedbackReport, rows []model.DMARCRow) error {
	if r.Kind != model.ReportDMARC {
		return model.Invalid("kind", "must be dmarc")
	}
	for i := range rows {
		if err := rows[i].Validate(); err != nil {
			return fmt.Errorf("memory: feedback row: %w", err)
		}
	}
	return s.putReport(ctx, orgID, r, len(rows), func(e *feedbackEntry) { e.dmarc = slices.Clone(rows) })
}

// PutTLSReport implements ports.FeedbackStore.
func (s *view) PutTLSReport(ctx context.Context, orgID model.OrgID, r model.FeedbackReport, rows []model.TLSRow) error {
	if r.Kind != model.ReportTLSRPT {
		return model.Invalid("kind", "must be tlsrpt")
	}
	for i := range rows {
		if err := rows[i].Validate(); err != nil {
			return fmt.Errorf("memory: feedback row: %w", err)
		}
	}
	return s.putReport(ctx, orgID, r, len(rows), func(e *feedbackEntry) { e.tls = slices.Clone(rows) })
}

func (s *view) putReport(ctx context.Context, orgID model.OrgID, report model.FeedbackReport, n int, fill func(*feedbackEntry)) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := report.Validate(); err != nil {
		return fmt.Errorf("memory: feedback report: %w", err)
	}
	if n > model.MaxReportRows {
		return model.Invalid("rows", "too many rows")
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.domains[report.DomainID]; !ok || !sameTenant(orgID, d.OrgID) {
		return notFound("domain")
	}
	if _, ok := s.feedback[report.ID]; ok {
		return conflict("report")
	}
	k := keyOf(orgID, &report)
	if _, ok := s.feedbackKeys[k]; ok {
		return conflict("report")
	}
	report.Begin, report.End, report.ReceivedAt = report.Begin.UTC(), report.End.UTC(), report.ReceivedAt.UTC()
	e := &feedbackEntry{org: orgID, report: report}
	fill(e)
	s.feedback[report.ID] = e
	s.feedbackKeys[k] = report.ID
	return nil
}

// CountFeedbackReports implements ports.FeedbackStore.
func (s *view) CountFeedbackReports(ctx context.Context, orgID model.OrgID, domainID model.DomainID, since time.Time) (int, error) {
	if err := s.live(ctx); err != nil {
		return 0, err
	}
	if err := s.scope(orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, e := range s.feedback {
		if e.org == orgID && e.report.DomainID == domainID && !e.report.ReceivedAt.Before(since) {
			n++
		}
	}
	return n, nil
}

// matching returns the reports of q's domain and kind in its day range.
// It must be called with s.mu held.
func (s *view) matching(orgID model.OrgID, kind model.ReportKind, q *model.FeedbackQuery) []*feedbackEntry {
	var out []*feedbackEntry
	for _, e := range s.feedback {
		day := model.Day(e.report.Begin)
		if e.org == orgID && e.report.DomainID == q.DomainID && e.report.Kind == kind &&
			!day.Before(q.From) && !day.After(q.To) {
			out = append(out, e)
		}
	}
	return out
}

func (s *view) feedbackQuery(ctx context.Context, orgID model.OrgID, q *model.FeedbackQuery) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := q.Validate(); err != nil {
		return fmt.Errorf("memory: feedback query: %w", err)
	}
	return s.scope(orgID)
}

// FeedbackStats implements ports.FeedbackStore.
func (s *view) FeedbackStats(ctx context.Context, orgID model.OrgID, kind model.ReportKind, q model.FeedbackQuery, maxReporters int) (int64, []string, error) {
	if err := s.feedbackQuery(ctx, orgID, &q); err != nil {
		return 0, nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries := s.matching(orgID, kind, &q)
	reporters := make([]string, 0, len(entries))
	for i := range entries {
		reporters = append(reporters, entries[i].report.Reporter)
	}
	slices.Sort(reporters)
	reporters = slices.Compact(reporters)
	if len(reporters) > maxReporters {
		reporters = reporters[:max(maxReporters, 0)]
	}
	return int64(len(entries)), reporters, nil
}

// DMARCDays implements ports.FeedbackStore.
func (s *view) DMARCDays(ctx context.Context, orgID model.OrgID, query model.FeedbackQuery) ([]model.DMARCRow, error) {
	if err := s.feedbackQuery(ctx, orgID, &query); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	days := map[time.Time]model.DMARCRow{}
	for _, e := range s.matching(orgID, model.ReportDMARC, &query) {
		for _, r := range e.dmarc {
			d := days[r.Day]
			d.Day = r.Day
			d.Add(r)
			days[r.Day] = d
		}
	}
	out := make([]model.DMARCRow, 0, len(days))
	for _, d := range days {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b model.DMARCRow) int { return a.Day.Compare(b.Day) })
	return out[:min(len(out), query.Limit)], nil
}

// DMARCSources implements ports.FeedbackStore.
func (s *view) DMARCSources(ctx context.Context, orgID model.OrgID, query model.FeedbackQuery, perDay int) ([]model.DMARCRow, error) {
	if err := s.feedbackQuery(ctx, orgID, &query); err != nil {
		return nil, err
	}
	if perDay < 1 {
		return nil, model.Invalid("per_day", "must be positive")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	type key struct {
		day time.Time
		ip  string
	}
	sums := map[key]model.DMARCRow{}
	for _, e := range s.matching(orgID, model.ReportDMARC, &query) {
		for _, r := range e.dmarc {
			k := key{r.Day, r.SourceIP.String()}
			d := sums[k]
			d.Day, d.SourceIP = r.Day, r.SourceIP
			d.Add(r)
			sums[k] = d
		}
	}
	all := make([]model.DMARCRow, 0, len(sums))
	for _, d := range sums {
		all = append(all, d)
	}
	slices.SortFunc(all, func(a, b model.DMARCRow) int {
		if c := a.Day.Compare(b.Day); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Messages, a.Messages); c != 0 {
			return c
		}
		return a.SourceIP.Compare(b.SourceIP)
	})
	out := make([]model.DMARCRow, 0, min(len(all), query.Limit))
	n := 0
	for i := range all {
		if i > 0 && !all[i].Day.Equal(all[i-1].Day) {
			n = 0
		}
		n++
		if n > perDay {
			continue
		}
		if len(out) == query.Limit {
			break
		}
		out = append(out, all[i])
	}
	return out, nil
}

// TLSResults implements ports.FeedbackStore.
func (s *view) TLSResults(ctx context.Context, orgID model.OrgID, query model.FeedbackQuery) ([]model.TLSRow, error) {
	if err := s.feedbackQuery(ctx, orgID, &query); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	type key struct {
		day            time.Time
		policy, result string
	}
	sums := map[key]model.TLSRow{}
	for _, e := range s.matching(orgID, model.ReportTLSRPT, &query) {
		for _, r := range e.tls {
			k := key{r.Day, r.PolicyType, r.ResultType}
			d := sums[k]
			d.Day, d.PolicyType, d.ResultType = r.Day, r.PolicyType, r.ResultType
			d.Sessions += r.Sessions
			sums[k] = d
		}
	}
	out := make([]model.TLSRow, 0, len(sums))
	for _, d := range sums {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b model.TLSRow) int {
		if c := a.Day.Compare(b.Day); c != 0 {
			return c
		}
		if c := cmp.Compare(a.PolicyType, b.PolicyType); c != 0 {
			return c
		}
		return cmp.Compare(a.ResultType, b.ResultType)
	})
	return out[:min(len(out), query.Limit)], nil
}

// PurgeFeedbackReports implements ports.FeedbackStore.
func (s *view) PurgeFeedbackReports(ctx context.Context, before time.Time, limit int) (int, error) {
	if err := s.live(ctx); err != nil {
		return 0, err
	}
	if limit <= 0 || limit > ports.MaxFeedbackPurgeBatch {
		return 0, model.Invalid("limit", "must be between 1 and 10000")
	}
	if err := requireTime("before", before); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []model.FeedbackReport
	for _, e := range s.feedback {
		if (s.tenant == "" || e.org == s.tenant) && model.Day(e.report.Begin).Before(model.Day(before)) {
			due = append(due, e.report)
		}
	}
	slices.SortFunc(due, func(a, b model.FeedbackReport) int {
		if c := a.Begin.Compare(b.Begin); c != 0 {
			return c
		}
		return cmp.Compare(a.ID.String(), b.ID.String())
	})
	n := 0
	for i := range due {
		if n == limit {
			break
		}
		e := s.feedback[due[i].ID]
		delete(s.feedbackKeys, keyOf(e.org, &e.report))
		delete(s.feedback, due[i].ID)
		n++
	}
	return n, nil
}
