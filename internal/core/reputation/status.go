package reputation

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// DomainLister lists an organization's sending domains
// (ports.DomainStore).
type DomainLister interface {
	// ListDomains returns one page of the organization's domains.
	ListDomains(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Domain], error)
}

// SubjectStatus is one subject's breaker and rolling outcomes.
type SubjectStatus struct {
	// Breaker is the breaker (closed when none is stored).
	Breaker model.Breaker
	// DomainName is the sending domain of a domain subject.
	DomainName string
	// Short and Long are the outcomes of the short and long windows.
	Short, Long model.OutcomeCounts
}

// Thresholds are the limits the breakers apply.
type Thresholds struct {
	ShortWindow, LongWindow      time.Duration
	BounceWarn, BounceTrip       float64
	ComplaintWarn, ComplaintTrip float64
	MinAttempts, MinDelivered    int64
	MinEvents                    int64
	HalfOpenHourlyLimit          int
}

// Report is an organization's reputation as it may see it.
type Report struct {
	// Subjects are the organization's streams, then each domain's streams.
	Subjects []SubjectStatus
	// Volume is the volume anomaly hold.
	Volume model.Breaker
	// HourVolume is the current hour's admitted recipients.
	HourVolume int64
	// VolumeLimit is the current anomaly limit.
	VolumeLimit int64
	// Thresholds are the limits applied.
	Thresholds Thresholds
	// At is when the report was computed.
	At time.Time
}

// statusDomains bounds the domains of a report.
const statusDomains = model.MaxPageSize

// Status returns the reputation of p's organization: the breaker state and
// rolling outcome counts of each stream of the organization and of its
// sending domains (at most the first statusDomains), and the volume hold.
// It requires the analytics:read scope.
func (s *Service) Status(ctx context.Context, principal model.Principal) (Report, error) {
	if principal.OrgID == "" {
		return Report{}, model.ErrUnauthenticated
	}
	if !principal.HasScope(model.ScopeAnalyticsRead) {
		return Report{}, model.ErrPermissionDenied
	}
	if s.d.Domains == nil {
		return Report{}, fmt.Errorf("reputation: status: %w: no domain reader", model.ErrUnavailable)
	}
	now := s.d.Clock.Now()
	org := principal.OrgID
	stored, err := s.d.Store.ListBreakers(ctx, org)
	if err != nil {
		return Report{}, fmt.Errorf("reputation: status: %w", err)
	}
	byKey := make(map[string]model.Breaker, len(stored))
	for i := range stored {
		byKey[stored[i].Subject.Key()] = stored[i]
	}
	items, err := s.statusSubjects(ctx, org)
	if err != nil {
		return Report{}, err
	}
	report := Report{At: now, Thresholds: s.thresholds(), Subjects: make([]SubjectStatus, 0, len(items))}
	for _, it := range items {
		st := SubjectStatus{Breaker: model.ClosedBreaker(it.subj), DomainName: it.name}
		if b, ok := byKey[it.subj.Key()]; ok {
			st.Breaker = b
		}
		if st.Short, err = s.d.Store.Counts(ctx, it.subj, now, s.cfg.ShortWindow); err != nil {
			return Report{}, fmt.Errorf("reputation: status: %w", err)
		}
		if st.Long, err = s.d.Store.Counts(ctx, it.subj, now, s.cfg.LongWindow); err != nil {
			return Report{}, fmt.Errorf("reputation: status: %w", err)
		}
		report.Subjects = append(report.Subjects, st)
	}
	report.Volume = model.ClosedBreaker(model.VolumeSubject(org))
	if b, ok := byKey[report.Volume.Subject.Key()]; ok {
		report.Volume = b
	}
	if err := s.volumeStatus(ctx, org, now, &report); err != nil {
		return Report{}, err
	}
	return report, nil
}

// volumeStatus fills the current hour's volume and the anomaly limit.
func (s *Service) volumeStatus(ctx context.Context, org model.OrgID, now time.Time, report *Report) error {
	hour := now.Truncate(time.Hour)
	vols, err := s.d.Store.HourlyVolumes(ctx, org, hour, hour.Add(time.Hour))
	if err != nil {
		return fmt.Errorf("reputation: status: %w", err)
	}
	if len(vols) == 1 {
		report.HourVolume = vols[0]
	}
	if report.Volume.ExemptUntil.After(now) {
		return nil
	}
	report.VolumeLimit, err = s.anomalyLimit(ctx, org, now)
	return err
}

// statusItem is one subject of a report and its domain name.
type statusItem struct {
	subj model.ReputationSubject
	name string
}

// statusSubjects lists the organization's streams, then each domain's.
func (s *Service) statusSubjects(ctx context.Context, org model.OrgID) ([]statusItem, error) {
	page, err := s.d.Domains.ListDomains(ctx, org, model.PageRequest{Size: statusDomains})
	if err != nil {
		return nil, fmt.Errorf("reputation: status: domains: %w", err)
	}
	streams := []model.Stream{model.StreamTransactional, model.StreamMarketing}
	items := make([]statusItem, 0, 2*(len(page.Items)+1))
	for _, st := range streams {
		items = append(items, statusItem{subj: model.OrgSubject(org, st)})
	}
	for i := range page.Items {
		d := &page.Items[i]
		for _, st := range streams {
			items = append(items, statusItem{subj: model.DomainSubject(org, d.ID, st), name: d.Name})
		}
	}
	return items, nil
}

func (s *Service) thresholds() Thresholds {
	c := s.cfg
	return Thresholds{
		ShortWindow: c.ShortWindow, LongWindow: c.LongWindow, BounceWarn: c.BounceWarn, BounceTrip: c.BounceTrip,
		ComplaintWarn: c.ComplaintWarn, ComplaintTrip: c.ComplaintTrip, MinAttempts: c.MinAttempts,
		MinDelivered: c.MinDelivered, MinEvents: c.MinEvents, HalfOpenHourlyLimit: c.HalfOpenHourlyLimit,
	}
}
