// Package usage is the usage-metering use case (PLAN.md §3 block 17,
// ADR-027): the UsageService.GetUsage RPC, the day and month-to-date totals
// the quota gate and the billing adapter read, and the Aggregator that rolls
// the message ledger up into the durable usage record.
//
// The record lags the ledger by at most one aggregation interval (plus the
// time to work off a backlog). Real-time quota enforcement stays in the rate
// limiter (policy gate 6); the record is what invoices, dashboards and a
// rate-limiter re-seed after data loss read.
package usage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/provision"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// DefaultRangeDays is the span of a query without a start date.
const DefaultRangeDays = 30

// dateLayout is the wire format of a day (RFC 3339 full-date).
const dateLayout = time.DateOnly

// Deps are the service's dependencies; all are required.
type Deps struct {
	// Usage reads the usage record.
	Usage ports.UsageStore
	// Clock supplies "today" for the defaults.
	Clock ports.Clock
}

// Service serves usage queries.
type Service struct {
	usage ports.UsageStore
	clock ports.Clock
	orgs  ports.OrganizationStore
	plans *plan.Catalog
	// limits resolves the limits in force and mailboxes counts the use of one.
	limits    provision.Limits
	mailboxes MailboxCounter
}

// MailboxCounter counts the mailboxes of an organization (ports.InboxStore).
type MailboxCounter interface {
	CountMailboxes(ctx context.Context, orgID model.OrgID) (int, error)
}

// WithLimits makes PlanLimits report the limits the settings catalog puts in
// force, not only the plan's, and the number of mailboxes. It returns s.
func (s *Service) WithLimits(limits provision.Limits, mailboxes MailboxCounter) *Service {
	s.limits, s.mailboxes = limits, mailboxes
	return s
}

// New returns the service.
func New(d Deps) (*Service, error) {
	if d.Usage == nil || d.Clock == nil {
		return nil, errors.New("usage: Usage and Clock are required")
	}
	return &Service{usage: d.Usage, clock: d.Clock}, nil
}

// WithPlans turns on PlanLimits: orgs reads the organization's plan name and
// catalog holds the plans. It returns s.
func (s *Service) WithPlans(orgs ports.OrganizationStore, catalog *plan.Catalog) *Service {
	s.orgs, s.plans = orgs, catalog
	return s
}

// PlanReport is an organization's plan limits and the use so far.
type PlanReport struct {
	// Plan is the plan in force; its name is empty for an organization that
	// predates plans, whose own daily quota applies.
	Plan plan.Plan
	// AcceptedToday and AcceptedMonthToDate are the recipients accepted,
	// as metered so far.
	AcceptedToday, AcceptedMonthToDate int64
	// MailboxesUsed is the mailboxes the organization has.
	MailboxesUsed int
}

// PlanLimits returns the limits of the principal's organization (scope
// usage:read). Errors: ErrUnauthenticated, ErrPermissionDenied,
// ErrUnavailable when plans are not configured.
func (s *Service) PlanLimits(ctx context.Context, principal model.Principal) (PlanReport, error) {
	if principal.OrgID == "" {
		return PlanReport{}, model.ErrUnauthenticated
	}
	if !principal.HasScope(model.ScopeUsageRead) {
		return PlanReport{}, model.ErrPermissionDenied
	}
	if s.plans == nil || s.orgs == nil {
		return PlanReport{}, fmt.Errorf("usage: plans are not configured: %w", model.ErrUnavailable)
	}
	org, err := s.orgs.GetOrganization(ctx, principal.OrgID)
	if err != nil {
		return PlanReport{}, fmt.Errorf("usage: get organization: %w", err)
	}
	totals, err := s.Totals(ctx, principal.OrgID, s.clock.Now())
	if err != nil {
		return PlanReport{}, err
	}
	resolved, _ := s.plans.For(org)
	report := PlanReport{Plan: resolved, AcceptedToday: totals.Today.Accepted, AcceptedMonthToDate: totals.MonthToDate.Accepted}
	if s.limits != nil {
		if err := s.applyEffectiveLimits(ctx, org, &report.Plan); err != nil {
			return PlanReport{}, err
		}
	}
	if s.mailboxes != nil {
		if report.MailboxesUsed, err = s.mailboxes.CountMailboxes(ctx, principal.OrgID); err != nil {
			return PlanReport{}, fmt.Errorf("usage: count mailboxes: %w", err)
		}
	}
	return report, nil
}

// applyEffectiveLimits replaces the plan's limits by those the send gates and
// the mailbox create enforce (ADR-032): the same resolution, so what is
// reported is what refuses.
func (s *Service) applyEffectiveLimits(ctx context.Context, org model.Organization, limits *plan.Plan) error {
	for key, target := range map[string]*int{
		settings.KeyDailyQuota: &limits.DailySends, settings.KeyMCPHourlyBudget: &limits.MCPHourlyBudget,
	} {
		effective, err := s.limits.Effective(ctx, org, key)
		if err != nil {
			return fmt.Errorf("usage: %w", err)
		}
		if *target, err = effective.Int(0, math.MaxInt32); err != nil {
			return fmt.Errorf("usage: %s: %w", key, err)
		}
	}
	mailboxes, err := provision.ResolveMailboxLimits(ctx, s.limits, org)
	if err != nil {
		return fmt.Errorf("usage: %w", err)
	}
	limits.Mailboxes, limits.StorageBytes = 0, 0
	if mailboxes.Enforced {
		limits.Mailboxes, limits.StorageBytes = mailboxes.MaxCount, mailboxes.StorageBytes
	}
	return nil
}

// Query selects a usage report. Dates are RFC 3339 full-dates
// ("2026-12-01") in UTC; both are inclusive.
type Query struct {
	// StartDate is the first day; empty means DefaultRangeDays-1 days before
	// EndDate.
	StartDate string
	// EndDate is the last day; empty means today (UTC).
	EndDate string
	// Stream restricts the report to one stream (StreamAll: every stream).
	Stream model.Stream
}

// Report is a usage report.
type Report struct {
	// From and To are the resolved first and last days.
	From, To time.Time
	// Stream is the stream filter (StreamAll: every stream).
	Stream model.Stream
	// Days are the rows with traffic, by day, then stream.
	Days []model.UsageDay
	// Totals sums Days.
	Totals model.UsageCounters
}

// ParseDay parses an RFC 3339 full-date as a UTC day. Errors: ErrInvalid
// naming field.
func ParseDay(field, s string) (time.Time, error) {
	t, err := time.Parse(dateLayout, s)
	if err != nil {
		return time.Time{}, model.Invalid(field, "must be a date such as 2026-12-01")
	}
	return t.UTC(), nil
}

// FormatDay formats a UTC day as an RFC 3339 full-date.
func FormatDay(t time.Time) string { return t.UTC().Format(dateLayout) }

// Get returns p's organization's usage (scope usage:read). Errors:
// ErrUnauthenticated, ErrPermissionDenied, ErrInvalid (dates, a reversed
// range, more than model.MaxUsageDays days, an unknown stream).
func (s *Service) Get(ctx context.Context, principal model.Principal, q Query) (Report, error) {
	if principal.OrgID == "" {
		return Report{}, model.ErrUnauthenticated
	}
	if !principal.HasScope(model.ScopeUsageRead) {
		return Report{}, model.ErrPermissionDenied
	}
	f, err := s.filter(q)
	if err != nil {
		return Report{}, err
	}
	days, err := s.usage.ListUsage(ctx, principal.OrgID, f)
	if err != nil {
		return Report{}, fmt.Errorf("usage: list: %w", err)
	}
	r := Report{From: f.From, To: f.To, Stream: f.Stream, Days: days}
	for i := range days {
		r.Totals.Add(days[i].Counters)
	}
	return r, nil
}

func (s *Service) filter(q Query) (model.UsageFilter, error) {
	filter := model.UsageFilter{To: model.UTCDay(s.clock.Now()), Stream: q.Stream}
	var err error
	if q.EndDate != "" {
		if filter.To, err = ParseDay("end_date", q.EndDate); err != nil {
			return model.UsageFilter{}, err
		}
	}
	filter.From = filter.To.AddDate(0, 0, -(DefaultRangeDays - 1))
	if q.StartDate != "" {
		if filter.From, err = ParseDay("start_date", q.StartDate); err != nil {
			return model.UsageFilter{}, err
		}
	}
	if err := filter.Validate(); err != nil {
		return model.UsageFilter{}, fmt.Errorf("usage: %w", err)
	}
	return filter, nil
}

// Totals are an organization's metered totals for one UTC day and for its
// calendar month up to and including that day, across every stream.
type Totals struct {
	// Day is the UTC day.
	Day time.Time
	// Today sums the day.
	Today model.UsageCounters
	// MonthToDate sums the first of the month through Day.
	MonthToDate model.UsageCounters
}

// Totals returns orgID's totals for the UTC day of at. It is a platform
// read for the quota gate and the billing adapter (no principal); it
// reflects only what the aggregator has metered so far.
func (s *Service) Totals(ctx context.Context, orgID model.OrgID, at time.Time) (Totals, error) {
	day := model.UTCDay(at)
	first := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
	days, err := s.usage.ListUsage(ctx, orgID, model.UsageFilter{From: first, To: day})
	if err != nil {
		return Totals{}, fmt.Errorf("usage: totals: %w", err)
	}
	t := Totals{Day: day}
	for i := range days {
		t.MonthToDate.Add(days[i].Counters)
		if days[i].Day.Equal(day) {
			t.Today.Add(days[i].Counters)
		}
	}
	return t, nil
}
