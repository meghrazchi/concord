// Package mailscan is the use case behind MailScanService: it scans a raw
// message for a mailbox user who brings mail into the mailbox by another
// route than the inbound pipeline (concordctl mailbox import), with the
// scanner port the send path uses (ports.Scanner, ClamAV in production).
//
// The message is streamed to the scanner and never stored or logged. The
// service counts outcomes (metrics, no tenant or message labels) and audits
// every infected finding; a scanner that cannot answer is reported as
// VerdictUnavailable, never as clean.
package mailscan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// ActionInfectedFound is the audit action recorded when a scan finds a
// threat in mail a mailbox user was importing.
const ActionInfectedFound = "mailbox.import_infected"

// Verdict is the outcome of a scan that ran to a decision.
type Verdict string

// Verdicts.
const (
	VerdictClean       Verdict = "clean"
	VerdictInfected    Verdict = "infected"
	VerdictUnavailable Verdict = "unavailable"
)

// Result is the answer of ScanMessage.
type Result struct {
	Verdict Verdict
	// Signature names the threat; set only with VerdictInfected.
	Signature string
}

// Outcomes counted by concord_mail_scan_total: the verdicts and the
// refusals that never reached the scanner or never finished.
const (
	outcomeTooLarge    = "too_large"
	outcomeRateLimited = "rate_limited"
	outcomeInvalid     = "invalid"
)

// Default limits of Config.
const (
	DefaultMailboxPerMinute = 600
	DefaultOrgPerMinute     = 3000
	rateWindow              = time.Minute
)

// Config bounds the use of the scan.
type Config struct {
	// MaxMessageBytes is the largest message scanned (the core's message
	// limit); a larger one fails with MESSAGE_TOO_LARGE.
	MaxMessageBytes int64
	// MailboxPerMinute and OrgPerMinute are the scans one mailbox and one
	// organization may start per minute. Zero means the default.
	MailboxPerMinute int
	OrgPerMinute     int
}

// Deps are the dependencies of Service; every one but Meter and Logger is
// required.
type Deps struct {
	// Scanner scans the message.
	Scanner ports.Scanner
	// Limiter counts scans per mailbox and per organization.
	Limiter ports.RateLimiter
	// Tx runs the audit write of an infected finding.
	Tx ports.Transactor
	// Audit records infected findings.
	Audit *audit.Recorder
	// Meter records the outcomes; nil records nothing.
	Meter metric.Meter
	// Logger receives operational warnings (never message content);
	// nil discards them.
	Logger *slog.Logger
}

// Service scans messages. It is safe for concurrent use.
type Service struct {
	deps     Deps
	cfg      Config
	outcomes metric.Int64Counter
	logger   *slog.Logger
}

// New validates deps and returns the service.
func New(deps Deps, cfg Config) (*Service, error) {
	if deps.Scanner == nil || deps.Limiter == nil || deps.Tx == nil || deps.Audit == nil {
		return nil, errors.New("mailscan: a Scanner, Limiter, Tx and Audit are required")
	}
	if cfg.MaxMessageBytes <= 0 {
		return nil, errors.New("mailscan: MaxMessageBytes must be positive")
	}
	if cfg.MailboxPerMinute <= 0 {
		cfg.MailboxPerMinute = DefaultMailboxPerMinute
	}
	if cfg.OrgPerMinute <= 0 {
		cfg.OrgPerMinute = DefaultOrgPerMinute
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("mailscan")
	}
	outcomes, err := meter.Int64Counter("concord_mail_scan_total",
		metric.WithDescription("Malware scans of imported mail by outcome: clean, infected, unavailable, too_large, rate_limited, invalid."))
	if err != nil {
		return nil, fmt.Errorf("mailscan: metrics: %w", err)
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Service{deps: deps, cfg: cfg, outcomes: outcomes, logger: logger}, nil
}

// ScanMessage scans body for a mailbox app password principal. Errors:
// ErrPermissionDenied for any other principal; RATE_LIMITED when the mailbox
// or its organization used up its scans; MESSAGE_TOO_LARGE above the size
// limit; ErrInvalid for an empty message; ErrUnavailable when the rate
// limiter cannot answer.
func (s *Service) ScanMessage(ctx context.Context, principal model.Principal, body io.Reader) (Result, error) {
	if principal.Kind != model.CredentialMailbox || principal.MailboxID == "" || principal.OrgID == "" {
		return Result{}, model.ErrPermissionDenied
	}
	if err := s.allow(ctx, principal); err != nil {
		return Result{}, err
	}
	counted := &cappedReader{source: body, limit: s.cfg.MaxMessageBytes}
	verdict, err := s.deps.Scanner.Scan(ctx, counted)
	switch {
	case counted.exceeded:
		s.count(ctx, outcomeTooLarge)
		return Result{}, tooLarge(s.cfg.MaxMessageBytes)
	case counted.readErr != nil:
		return Result{}, fmt.Errorf("mailscan: reading the message: %w", counted.readErr)
	case counted.total == 0:
		s.count(ctx, outcomeInvalid)
		return Result{}, model.Invalid("content", "the message is empty")
	case err != nil:
		return s.unavailable(ctx, err)
	case verdict.Clean:
		s.count(ctx, string(VerdictClean))
		return Result{Verdict: VerdictClean}, nil
	}
	s.count(ctx, string(VerdictInfected))
	s.auditInfected(ctx, principal)
	return Result{Verdict: VerdictInfected, Signature: verdict.Signature}, nil
}

// unavailable maps a scanner failure that is not the caller's doing: the
// scanner could not answer, so the message is reported unscanned.
func (s *Service) unavailable(ctx context.Context, err error) (Result, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Result{}, fmt.Errorf("mailscan: %w", err)
	}
	s.logger.WarnContext(ctx, "mail scan unavailable", "error", err)
	s.count(ctx, string(VerdictUnavailable))
	return Result{Verdict: VerdictUnavailable}, nil
}

// allow takes one scan from the mailbox's and the organization's budget.
func (s *Service) allow(ctx context.Context, principal model.Principal) error {
	budgets := []struct {
		key   string
		limit int
	}{
		{"org:" + string(principal.OrgID) + ":mailbox:" + string(principal.MailboxID) + ":import_scan:minute", s.cfg.MailboxPerMinute},
		{"org:" + string(principal.OrgID) + ":import_scan:minute", s.cfg.OrgPerMinute},
	}
	for _, budget := range budgets {
		decision, err := s.deps.Limiter.Allow(ctx, budget.key, ports.RateLimit{Limit: budget.limit, Window: rateWindow}, 1)
		if err != nil {
			return fmt.Errorf("mailscan: rate limiter: %w", model.ErrUnavailable)
		}
		if !decision.Allowed {
			s.count(ctx, outcomeRateLimited)
			retryAfter := strconv.Itoa(max(int(decision.RetryAfter.Seconds()), 1))
			return &model.RejectionError{
				Reason:   reason.RateLimited,
				Message:  "too many scans; retry after " + retryAfter + " seconds",
				Metadata: map[string]string{"retry_after": retryAfter},
			}
		}
	}
	return nil
}

// auditInfected records the finding. The verdict stands if the audit write
// fails: the message is infected either way.
func (s *Service) auditInfected(ctx context.Context, principal model.Principal) {
	err := s.deps.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.deps.Audit.Record(ctx, tx.Audit, principal, audit.Entry{
			Action: ActionInfectedFound, ResultReason: string(reason.MalwareDetected),
		})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		s.logger.WarnContext(ctx, "audit of an infected import failed", "error", err)
	}
}

func (s *Service) count(ctx context.Context, outcome string) {
	s.outcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func tooLarge(limit int64) error {
	return &model.RejectionError{
		Reason:   reason.MessageTooLarge,
		Message:  fmt.Sprintf("the message exceeds the size limit of %d bytes", limit),
		Metadata: map[string]string{"limit_bytes": strconv.FormatInt(limit, 10)},
	}
}

// errTooLarge stops the scanner's read once the cap is passed.
var errTooLarge = errors.New("message above the size cap")

// cappedReader counts what the scanner reads and refuses to go past limit,
// so the core never forwards more than the size cap to the scanner.
type cappedReader struct {
	source   io.Reader
	limit    int64
	total    int64
	exceeded bool
	// readErr is a failure of the source (a broken stream), not of the
	// scanner.
	readErr error
}

func (r *cappedReader) Read(buffer []byte) (int, error) {
	if r.exceeded {
		return 0, errTooLarge
	}
	count, err := r.source.Read(buffer)
	r.total += int64(count)
	if r.total > r.limit {
		r.exceeded = true
		return 0, errTooLarge
	}
	if err != nil && !errors.Is(err, io.EOF) {
		r.readErr = err
	}
	return count, err //nolint:wrapcheck // io.Reader contract: EOF must pass through unchanged
}
