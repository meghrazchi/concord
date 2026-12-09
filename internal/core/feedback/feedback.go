// Package feedback ingests and summarizes the deliverability feedback
// mailbox providers send about a sending domain (docs/DELIVERABILITY.md
// §7): DMARC aggregate reports (RFC 7489) and SMTP TLS reports
// (RFC 8460), addressed to the per-domain report addresses of the DNS plan
// (token.go).
//
// Ingest is called by the platform's report mailbox (the inbound path of
// PLAN.md Phase 4) and by operators (concordctl deliverability
// import-report) through FeedbackIngestService. It parses the report with
// the bounded parsers of package report, maps it to a domain through the
// HMAC token of the recipient address and the domain the report is about
// (both must agree, or the report is dropped), and stores the aggregated
// rows in one tenant transaction, idempotently per reporter and report ID.
// Ingestion is never on the send path: the send path does not read
// reports, and a report only ever adds a warning to the reputation
// breakers (CauseDMARCFailures), never a pause.
package feedback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/feedback/report"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Defaults and bounds.
const (
	// DefaultDailyQuota bounds the reports stored per domain per 24 hours.
	// Real reporters send one report per domain and day each, so this only
	// stops a flood of fabricated reports to a published address.
	DefaultDailyQuota = 200
	// DefaultFailureRate is the DMARC failure rate of the platform's own
	// egress IPs in one report at which the domain's breakers warn.
	DefaultFailureRate = 0.05
	// DefaultFailureMinMessages is the fewest messages from platform IPs
	// in one report that the failure rate is judged on.
	DefaultFailureMinMessages = 50
	// DefaultWarnFor is how long a DMARC failure warning holds.
	DefaultWarnFor = 72 * time.Hour
	// SourcesPerDay bounds the source IPs of one day of a summary.
	SourcesPerDay = 100
	// MaxReporters bounds the reporters listed in a summary.
	MaxReporters = 20
	// maxSummaryRows bounds the rows one summary reads.
	maxSummaryRows = model.MaxSummaryDays * SourcesPerDay
)

// Signaler receives the DMARC failure warnings (implemented by
// *reputation.Service).
type Signaler interface {
	// Warn warns subj's breaker with cause until until.
	Warn(ctx context.Context, subj model.ReputationSubject, cause model.BreakerCause, until time.Time) error
}

// Deps are the service's dependencies. Signals, PlatformIPs, Logger and
// Meter are optional.
type Deps struct {
	// Tx stores reports and reads summaries in tenant transactions.
	Tx ports.Transactor
	// Domains finds the domain a report is about (a platform lookup: the
	// tenant is unknown until the domain is found).
	Domains ports.DomainStore
	// Tokens verifies the address token; nil disables Ingest (the
	// summaries still work).
	Tokens *Tokens
	// IDs generates report and audit IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Signals receives DMARC failure warnings; nil sends none.
	Signals Signaler
	// PlatformIPs returns the platform's egress IPs (the inventory);
	// nil or empty disables the failure warning and the platform_ip flag.
	PlatformIPs func() []netip.Addr
	// Logger receives operational logs (no report content).
	Logger *slog.Logger
	// Meter records ingestion metrics (no organization label).
	Meter metric.Meter
}

// Config tunes the service. Zero values take the defaults.
type Config struct {
	// DailyQuota bounds the reports stored per domain per 24 hours.
	DailyQuota int
	// FailureRate and FailureMinMessages decide the DMARC failure warning.
	FailureRate        float64
	FailureMinMessages int64
	// WarnFor is how long the warning holds.
	WarnFor time.Duration
}

func (c Config) withDefaults() Config {
	if c.DailyQuota == 0 {
		c.DailyQuota = DefaultDailyQuota
	}
	if c.FailureRate == 0 {
		c.FailureRate = DefaultFailureRate
	}
	if c.FailureMinMessages == 0 {
		c.FailureMinMessages = DefaultFailureMinMessages
	}
	if c.WarnFor == 0 {
		c.WarnFor = DefaultWarnFor
	}
	return c
}

// Service is the feedback use case. It is safe for concurrent use.
type Service struct {
	d        Deps
	cfg      Config
	recorder *audit.Recorder

	ingested    metric.Int64Counter
	failures    metric.Int64Counter
	tlsFailures metric.Int64Counter
}

// New validates deps and returns the service.
func New(deps Deps, cfg Config) (*Service, error) {
	if deps.Tx == nil || deps.Domains == nil || deps.IDs == nil || deps.Clock == nil {
		return nil, errors.New("feedback: transactor, domains, ids and clock are required")
	}
	cfg = cfg.withDefaults()
	if cfg.DailyQuota < 1 || cfg.FailureRate <= 0 || cfg.FailureRate > 1 || cfg.FailureMinMessages < 1 || cfg.WarnFor < time.Hour {
		return nil, errors.New("feedback: invalid configuration")
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("feedback")
	}
	service := &Service{d: deps, cfg: cfg, recorder: audit.NewRecorder(deps.IDs, deps.Clock)}
	var err error
	if service.ingested, err = meter.Int64Counter("concord_feedback_reports_total",
		metric.WithDescription("Feedback reports received, by kind and outcome (stored, duplicate, dropped, invalid)."),
		metric.WithUnit("{report}")); err != nil {
		return nil, fmt.Errorf("feedback: metric: %w", err)
	}
	var tlsErr error
	service.failures, err = meter.Int64Counter("concord_feedback_dmarc_platform_failures_total",
		metric.WithDescription("Messages from the platform's egress IPs that DMARC reports show failing DMARC."),
		metric.WithUnit("{message}"))
	service.tlsFailures, tlsErr = meter.Int64Counter("concord_tls_rpt_failure_total",
		metric.WithDescription("Failed TLS sessions reported by stored SMTP TLS reports (RFC 8460) for customer "+
			"domains, by policy type and result type (no domain: the console shows each domain's reports)."),
		metric.WithUnit("{session}"))
	if err = errors.Join(err, tlsErr); err != nil {
		return nil, fmt.Errorf("feedback: metric: %w", err)
	}
	return service, nil
}

// Result is the outcome of Ingest.
type Result struct {
	// Outcome is stored, duplicate or dropped.
	Outcome model.FeedbackIngest
	// Kind is the report format.
	Kind model.ReportKind
}

// parsed is a report reduced to what is stored.
type parsed struct {
	header  model.FeedbackReport
	domains []string // the domains the report is about, in order
	dmarc   *model.DMARCReport
	tls     *model.TLSReport
}

// Ingest parses raw, a report sent to recipient, and stores it. Errors:
// model.ErrInvalid for a malformed recipient or report (do not retry);
// store errors (model.ErrUnavailable: retry). A well-formed report that is
// not kept is IngestDropped, not an error.
func (s *Service) Ingest(ctx context.Context, recipient string, raw []byte) (Result, error) {
	if s.d.Tokens == nil {
		return Result{}, fmt.Errorf("feedback: no report token secrets are configured: %w", model.ErrUnavailable)
	}
	rcpt, err := ParseRecipient(recipient)
	if err != nil {
		s.count(ctx, "", "invalid")
		return Result{}, err
	}
	res := Result{Kind: rcpt.Kind}
	parsedReport, err := s.parse(rcpt.Kind, raw)
	if err != nil {
		s.count(ctx, rcpt.Kind, "invalid")
		return Result{}, err
	}
	dom, ok, err := s.resolve(ctx, rcpt.Token, parsedReport.domains)
	if err != nil {
		return Result{}, err
	}
	if !ok {
		s.count(ctx, rcpt.Kind, string(model.IngestDropped))
		s.d.Logger.InfoContext(ctx, "feedback report dropped", "kind", string(rcpt.Kind), "reason", "token")
		res.Outcome = model.IngestDropped
		return res, nil
	}
	res.Outcome, err = s.store(ctx, dom, parsedReport)
	if err != nil {
		return Result{}, err
	}
	s.count(ctx, rcpt.Kind, string(res.Outcome))
	if res.Outcome == model.IngestStored && parsedReport.dmarc != nil {
		s.judge(ctx, dom, parsedReport.dmarc)
	}
	if res.Outcome == model.IngestStored && parsedReport.tls != nil {
		s.countTLSFailures(ctx, report.AggregateTLS(*parsedReport.tls, dom.Name))
	}
	return res, nil
}

// countTLSFailures counts the failed sessions of a stored TLS report (its
// rows about the domain, as stored) by policy type and result type, both
// closed sets after parsing.
func (s *Service) countTLSFailures(ctx context.Context, rows []model.TLSRow) {
	for _, r := range rows {
		if r.ResultType != model.TLSResultSuccess {
			s.tlsFailures.Add(ctx, r.Sessions, metric.WithAttributes(
				attribute.String("policy_type", r.PolicyType), attribute.String("result_type", r.ResultType)))
		}
	}
}

func (s *Service) count(ctx context.Context, kind model.ReportKind, outcome string) {
	s.ingested.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", string(kind)), attribute.String("outcome", outcome)))
}

// parse decodes and parses raw as kind.
func (s *Service) parse(kind model.ReportKind, raw []byte) (parsed, error) {
	data, err := report.Decode(raw)
	if err != nil {
		return parsed{}, err //nolint:wrapcheck // a validation error
	}
	now := s.d.Clock.Now()
	if kind == model.ReportDMARC {
		r, err := report.ParseDMARC(data, now)
		if err != nil {
			return parsed{}, err //nolint:wrapcheck // a validation error
		}
		return parsed{
			header:  model.FeedbackReport{Kind: kind, ReportID: r.ReportID, Reporter: r.Reporter, Begin: r.Begin, End: r.End},
			domains: []string{r.Domain}, dmarc: &r,
		}, nil
	}
	r, err := report.ParseTLSRPT(data, now)
	if err != nil {
		return parsed{}, err //nolint:wrapcheck // a validation error
	}
	p := parsed{
		header: model.FeedbackReport{Kind: kind, ReportID: r.ReportID, Reporter: r.Reporter, Begin: r.Begin, End: r.End},
		tls:    &r,
	}
	for i := range r.Policies {
		if d := r.Policies[i].Domain; !slices.Contains(p.domains, d) {
			p.domains = append(p.domains, d)
		}
	}
	return p, nil
}

// maxCandidateDomains bounds the domain lookups of one report.
const maxCandidateDomains = 8

// resolve finds the domain the report is about whose token is token. The
// report's own domain claims only name candidates: a candidate is taken
// only when the address token is that domain's.
func (s *Service) resolve(ctx context.Context, token string, names []string) (model.Domain, bool, error) {
	for i, name := range names {
		if i == maxCandidateDomains {
			break
		}
		d, err := s.d.Domains.LookupDomainByName(ctx, name)
		if errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			return model.Domain{}, false, fmt.Errorf("feedback: domain: %w", err)
		}
		if s.d.Tokens.Verify(d.ID, token) {
			return d, true, nil
		}
	}
	return model.Domain{}, false, nil
}

// store writes the report for dom, within the daily quota.
func (s *Service) store(ctx context.Context, dom model.Domain, parsedReport parsed) (model.FeedbackIngest, error) {
	id, err := s.d.IDs.NewUUID()
	if err != nil {
		return "", fmt.Errorf("feedback: %w", err)
	}
	now := s.d.Clock.Now()
	header := parsedReport.header
	header.ID, header.DomainID, header.ReceivedAt = id, dom.ID, now
	outcome := model.IngestStored
	err = s.d.Tx.InTenantTx(ctx, dom.OrgID, func(ctx context.Context, tx ports.Stores) error {
		n, err := tx.Feedback.CountFeedbackReports(ctx, dom.OrgID, dom.ID, now.Add(-24*time.Hour))
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		if n >= s.cfg.DailyQuota {
			outcome = model.IngestDropped
			return nil
		}
		if parsedReport.dmarc != nil {
			err = tx.Feedback.PutDMARCReport(ctx, dom.OrgID, header, report.AggregateDMARC(*parsedReport.dmarc))
		} else {
			err = tx.Feedback.PutTLSReport(ctx, dom.OrgID, header, report.AggregateTLS(*parsedReport.tls, dom.Name))
		}
		if errors.Is(err, model.ErrConflict) {
			outcome = model.IngestDuplicate
			return nil
		}
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		sum := sha256.Sum256([]byte(string(header.Kind) + "\x00" + header.Reporter + "\x00" + header.ReportID))
		_, err = s.recorder.RecordSystem(ctx, tx.Audit, dom.OrgID, audit.Entry{
			Action: "feedback_report." + string(header.Kind) + ".ingest", ArgsSHA256: hex.EncodeToString(sum[:]),
			ResultReason: audit.ResultOK,
		})
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return "", fmt.Errorf("feedback: store: %w", err)
	}
	if outcome == model.IngestDropped {
		s.d.Logger.WarnContext(ctx, "feedback report dropped", "org_id", string(dom.OrgID),
			"domain_id", string(dom.ID), "kind", string(header.Kind), "reason", "daily_quota")
	}
	return outcome, nil
}

// platformSet returns the platform's egress IPs as a set.
func (s *Service) platformSet() map[netip.Addr]bool {
	if s.d.PlatformIPs == nil {
		return nil
	}
	ips := s.d.PlatformIPs()
	set := make(map[netip.Addr]bool, len(ips))
	for _, ip := range ips {
		set[ip.Unmap()] = true
	}
	return set
}

// judge warns the domain's breakers when the report shows the platform's
// own IPs failing DMARC for it: mail Concord signs should always align,
// so failures there mean a broken DKIM record, a changed DMARC policy or
// a misrouted stream. Other sources (the customer's other senders,
// spoofers) are reported in the summary but never warn. A warning failure
// is logged, not returned: the report is stored either way.
func (s *Service) judge(ctx context.Context, dom model.Domain, r *model.DMARCReport) {
	platform := s.platformSet()
	if len(platform) == 0 {
		return
	}
	var total model.DMARCRow
	for _, row := range report.AggregateDMARC(*r) {
		if platform[row.SourceIP.Unmap()] {
			total.Add(row)
		}
	}
	if total.Failed() > 0 {
		s.failures.Add(ctx, total.Failed())
	}
	if total.Messages < s.cfg.FailureMinMessages ||
		float64(total.Failed()) < s.cfg.FailureRate*float64(total.Messages) || s.d.Signals == nil {
		return
	}
	until := s.d.Clock.Now().Add(s.cfg.WarnFor)
	var errs []error
	for _, stream := range []model.Stream{model.StreamTransactional, model.StreamMarketing} {
		errs = append(errs, s.d.Signals.Warn(ctx, model.DomainSubject(dom.OrgID, dom.ID, stream), model.CauseDMARCFailures, until))
	}
	s.d.Logger.WarnContext(ctx, "dmarc failures from platform ips", "org_id", string(dom.OrgID),
		"domain_id", string(dom.ID), "messages", total.Messages, "failed", total.Failed())
	if err := errors.Join(errs...); err != nil {
		s.d.Logger.ErrorContext(ctx, "dmarc failure warning failed", "org_id", string(dom.OrgID), "error", err)
	}
}
