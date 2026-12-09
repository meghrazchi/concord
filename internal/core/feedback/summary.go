package feedback

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// DMARCSource is one source IP of a summary day.
type DMARCSource struct {
	// Row holds the IP and its counts.
	Row model.DMARCRow
	// Platform reports whether the IP is one of the platform's egress IPs.
	Platform bool
}

// DMARCDay is one day of a DMARC summary.
type DMARCDay struct {
	// Day is the UTC day.
	Day time.Time
	// Total sums the day.
	Total model.DMARCRow
	// Sources are the day's top source IPs (at most SourcesPerDay).
	Sources []DMARCSource
}

// DMARCSummary is a domain's DMARC summary.
type DMARCSummary struct {
	// DomainName is the domain's name.
	DomainName string
	// Days are the days with reports, oldest first.
	Days []DMARCDay
	// Total sums the period.
	Total model.DMARCRow
	// Reports is the number of reports of the period.
	Reports int64
	// Reporters are up to MaxReporters reporting organizations (untrusted).
	Reporters []string
}

// TLSDay is one day of a TLS report summary.
type TLSDay struct {
	// Day is the UTC day.
	Day time.Time
	// Successful and Failed sum the day's sessions.
	Successful, Failed int64
	// Results are the per policy and result type counts.
	Results []model.TLSRow
}

// TLSSummary is a domain's TLS report summary.
type TLSSummary struct {
	// DomainName is the domain's name.
	DomainName string
	// Days are the days with reports, oldest first.
	Days []TLSDay
	// Successful and Failed sum the period.
	Successful, Failed int64
	// Reports is the number of reports of the period.
	Reports int64
	// Reporters are up to MaxReporters reporting organizations (untrusted).
	Reporters []string
}

// period validates days (0 means model.DefaultSummaryDays) and returns the
// query of domainID ending today.
func (s *Service) period(domainID model.DomainID, days int) (model.FeedbackQuery, error) {
	if days == 0 {
		days = model.DefaultSummaryDays
	}
	if days < 1 || days > model.MaxSummaryDays {
		return model.FeedbackQuery{}, model.Invalid("days", "must be between 1 and 400")
	}
	if _, err := model.ParseDomainID(string(domainID)); err != nil {
		return model.FeedbackQuery{}, err //nolint:wrapcheck // a validation error
	}
	to := model.Day(s.d.Clock.Now())
	return model.FeedbackQuery{
		DomainID: domainID, From: to.AddDate(0, 0, -(days - 1)), To: to, Limit: maxSummaryRows,
	}, nil
}

// authorize checks p for analytics:read.
func authorize(p model.Principal) error {
	if p.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !p.HasScope(model.ScopeAnalyticsRead) {
		return model.ErrPermissionDenied
	}
	return nil
}

// DMARCSummary returns the DMARC summary of p's domain domainID over the
// last days days (analytics:read). Errors: model.ErrNotFound for a domain
// of another organization; model.ErrInvalid for days outside 1..400.
func (s *Service) DMARCSummary(ctx context.Context, principal model.Principal, domainID model.DomainID, days int) (DMARCSummary, error) {
	if err := authorize(principal); err != nil {
		return DMARCSummary{}, err
	}
	period, err := s.period(domainID, days)
	if err != nil {
		return DMARCSummary{}, err
	}
	var out DMARCSummary
	var totals, sources []model.DMARCRow
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		d, err := tx.Domains.GetDomain(ctx, principal.OrgID, domainID)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		out.DomainName = d.Name
		if out.Reports, out.Reporters, err = tx.Feedback.FeedbackStats(ctx, principal.OrgID, model.ReportDMARC, period, MaxReporters); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		if totals, err = tx.Feedback.DMARCDays(ctx, principal.OrgID, period); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		sources, err = tx.Feedback.DMARCSources(ctx, principal.OrgID, period, SourcesPerDay)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return DMARCSummary{}, fmt.Errorf("feedback: dmarc summary: %w", err)
	}
	platform := s.platformSet()
	byDay := make(map[time.Time]int, len(totals))
	out.Days = make([]DMARCDay, len(totals))
	for i, t := range totals {
		out.Days[i] = DMARCDay{Day: t.Day, Total: t}
		out.Total.Add(t)
		byDay[t.Day] = i
	}
	for _, r := range sources {
		if i, ok := byDay[r.Day]; ok {
			out.Days[i].Sources = append(out.Days[i].Sources, DMARCSource{Row: r, Platform: platform[r.SourceIP.Unmap()]})
		}
	}
	return out, nil
}

// TLSSummary returns the TLS report summary of p's domain domainID over
// the last days days (analytics:read). Errors as DMARCSummary.
func (s *Service) TLSSummary(ctx context.Context, principal model.Principal, domainID model.DomainID, days int) (TLSSummary, error) {
	if err := authorize(principal); err != nil {
		return TLSSummary{}, err
	}
	period, err := s.period(domainID, days)
	if err != nil {
		return TLSSummary{}, err
	}
	var out TLSSummary
	var rows []model.TLSRow
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		d, err := tx.Domains.GetDomain(ctx, principal.OrgID, domainID)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		out.DomainName = d.Name
		if out.Reports, out.Reporters, err = tx.Feedback.FeedbackStats(ctx, principal.OrgID, model.ReportTLSRPT, period, MaxReporters); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		rows, err = tx.Feedback.TLSResults(ctx, principal.OrgID, period)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return TLSSummary{}, fmt.Errorf("feedback: tls summary: %w", err)
	}
	for _, row := range rows {
		if n := len(out.Days); n == 0 || !out.Days[n-1].Day.Equal(row.Day) {
			out.Days = append(out.Days, TLSDay{Day: row.Day})
		}
		d := &out.Days[len(out.Days)-1]
		d.Results = append(d.Results, row)
		if row.ResultType == model.TLSResultSuccess {
			d.Successful += row.Sessions
			out.Successful += row.Sessions
		} else {
			d.Failed += row.Sessions
			out.Failed += row.Sessions
		}
	}
	return out, nil
}
