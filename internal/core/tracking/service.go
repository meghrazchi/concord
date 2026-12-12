package tracking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// HostLabel is the label of the tracking host below a sending domain:
// links.<domain>.
const HostLabel = "links"

// Host returns the tracking host of a sending domain name.
func Host(domainName string) string { return HostLabel + "." + domainName }

// EventDetail is the detail of an opened or clicked event: the class of the
// client and, for a click, the position of the link in the message. It
// contains neither the URL nor anything about the client but its class.
func EventDetail(class Class, kind Kind, link int) string {
	detail := "class=" + string(class)
	if kind == KindClick {
		detail += " link=" + strconv.Itoa(link)
	}
	return detail
}

// errUnknown is the single answer for every token that cannot be acted on:
// malformed, forged, expired, from a dropped secret, or presented on a host
// that is not the message's tracking host. It matches model.ErrNotFound, so
// callers cannot tell a forged token from a stale one.
var errUnknown = fmt.Errorf("tracking: unknown token: %w", model.ErrNotFound)

// Token failure reasons (the reason label of
// concord_tracking_token_failures_total).
const (
	reasonInvalid      = "invalid"
	reasonExpired      = "expired"
	reasonWrongKind    = "wrong_kind"
	reasonHostMismatch = "host_mismatch"
	reasonSuspended    = "domain_suspended"
)

// Event outcomes (the outcome label of concord_tracking_events_total).
const (
	outcomeRecorded     = "recorded"
	outcomeNotRecorded  = "not_recorded"
	outcomeDomainOff    = "domain_off"
	outcomeSuppressed   = "suppressed"
	outcomeMessageGone  = "message_gone"
	outcomeStoreFailure = "error"
)

// ServiceDeps are the service's dependencies; all but Meter are required.
type ServiceDeps struct {
	// Tx runs the tenant transaction that reads the message and records the
	// event.
	Tx ports.Transactor
	// Codec opens tokens.
	Codec *Codec
	// IDs generates event IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational logs (never addresses, tokens or URLs).
	Logger *slog.Logger
	// Meter records outcomes; nil records nothing.
	Meter metric.Meter
}

// Service is the click and open tracking use case behind the edge role's
// GET /c/{token} and GET /o/{token}. It is safe for concurrent use.
type Service struct {
	d        ServiceDeps
	failures metric.Int64Counter
	events   metric.Int64Counter
}

// NewService validates deps and returns the service.
func NewService(deps ServiceDeps) (*Service, error) {
	if deps.Tx == nil || deps.Codec == nil || deps.IDs == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("tracking: every dependency except Meter is required")
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("tracking")
	}
	failures, err := meter.Int64Counter("concord_tracking_token_failures_total",
		metric.WithDescription("Tracking requests refused by reason (invalid, expired, wrong_kind, host_mismatch, domain_suspended)."))
	if err != nil {
		return nil, fmt.Errorf("tracking: metrics: %w", err)
	}
	events, err := meter.Int64Counter("concord_tracking_events_total",
		metric.WithDescription("Valid tracking requests by kind (click, open), client class (human, likely_bot, prefetch) and "+
			"outcome (recorded, domain_off, suppressed, message_gone, error); the machine share of opens is the non-human classes."))
	if err != nil {
		return nil, fmt.Errorf("tracking: metrics: %w", err)
	}
	return &Service{d: deps, failures: failures, events: events}, nil
}

// Request is one tracking request as the edge saw it.
type Request struct {
	// Token is the last path segment of the tracking URL.
	Token string
	// Host is the Host header of the request, which must be the message's
	// tracking host.
	Host string
	// UserAgent is the request's User-Agent header; it is classified and
	// dropped, never stored or logged.
	UserAgent string
	// DeclaredPrefetch is whether the request said it is a prefetch.
	DeclaredPrefetch bool
}

// Click returns the destination of a click token and, unless the domain
// turned tracking off or the recipient is suppressed, records a "clicked"
// event (which enqueues the email.clicked webhook through the fan-out). The
// destination is the one sealed in the token: nothing in the request can
// change it. Errors: model.ErrNotFound for every token that is not valid, is
// expired, is not a click token, is presented on another host or belongs to
// a suspended domain (the same answer for each, and no destination);
// model.ErrUnavailable (wrapped) when the store is down, in which case the
// edge may retry.
func (s *Service) Click(ctx context.Context, req Request) (string, error) {
	token, err := s.verify(ctx, req, KindClick)
	if err != nil {
		return "", err
	}
	if err := s.record(ctx, req, token); err != nil {
		return "", err
	}
	return token.URL, nil
}

// Open validates an open token and, unless the domain turned tracking off or
// the recipient is suppressed, records an "opened" event (webhook
// email.opened). Machine opens (class prefetch or likely_bot) are recorded
// and marked in the event detail, not dropped. Errors: as Click.
func (s *Service) Open(ctx context.Context, req Request) error {
	token, err := s.verify(ctx, req, KindOpen)
	if err != nil {
		return err
	}
	return s.record(ctx, req, token)
}

func (s *Service) fail(ctx context.Context, reason string) error {
	s.failures.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
	return errUnknown
}

func (s *Service) verify(ctx context.Context, req Request, kind Kind) (Token, error) {
	token, err := s.d.Codec.Decode(req.Token)
	switch {
	case err != nil:
		return Token{}, s.fail(ctx, reasonInvalid)
	case token.Kind != kind:
		return Token{}, s.fail(ctx, reasonWrongKind)
	case token.Expired(s.d.Clock.Now()):
		return Token{}, s.fail(ctx, reasonExpired)
	}
	return token, nil
}

// record checks the token against the message and records the event. A
// message or domain that is gone (deleted, or past its retention) is not an
// error: the token is still authentic, so a click still reaches its
// destination, and there is nothing to record against.
func (s *Service) record(ctx context.Context, req Request, token Token) error {
	class := Classify(req.UserAgent, req.DeclaredPrefetch)
	outcome := outcomeNotRecorded
	err := s.d.Tx.InTenantTx(ctx, token.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		outcome, err = s.recordIn(ctx, tx, req, token, class)
		return err
	})
	switch {
	case errors.Is(err, errHostMismatch):
		return s.fail(ctx, reasonHostMismatch)
	case errors.Is(err, errSuspended):
		return s.fail(ctx, reasonSuspended)
	case err != nil:
		s.count(ctx, token.Kind, class, outcomeStoreFailure)
		return fmt.Errorf("tracking: recording: %w", err)
	}
	s.count(ctx, token.Kind, class, outcome)
	return nil
}

var (
	errHostMismatch = errors.New("tracking: host is not the message's tracking host")
	errSuspended    = errors.New("tracking: domain is suspended")
)

func (s *Service) recordIn(ctx context.Context, tx ports.Stores, req Request, token Token, class Class) (string, error) {
	message, err := tx.Messages.GetMessage(ctx, token.OrgID, token.MessageID)
	if errors.Is(err, model.ErrNotFound) {
		return outcomeMessageGone, nil
	}
	if err != nil {
		return "", err //nolint:wrapcheck // wrapped by record
	}
	domain, err := tx.Domains.GetDomain(ctx, token.OrgID, message.DomainID)
	if errors.Is(err, model.ErrNotFound) {
		return outcomeMessageGone, nil
	}
	if err != nil {
		return "", err //nolint:wrapcheck // wrapped by record
	}
	if normalizeHost(req.Host) != Host(domain.Name) {
		return "", errHostMismatch
	}
	switch {
	case domain.Status == model.DomainSuspended:
		return "", errSuspended
	case !domain.TrackingEnabled:
		return outcomeDomainOff, nil
	case token.Recipient >= len(message.Recipients):
		return outcomeMessageGone, nil
	}
	email := message.Recipients[token.Recipient].Email
	_, err = tx.Suppressions.FindSuppression(ctx, token.OrgID, email, message.Stream)
	switch {
	case err == nil:
		return outcomeSuppressed, nil
	case !errors.Is(err, model.ErrNotFound):
		return "", err //nolint:wrapcheck // wrapped by record
	}
	id, err := s.d.IDs.NewUUID()
	if err != nil {
		return "", fmt.Errorf("event id: %w", err)
	}
	eventType := model.EventOpened
	if token.Kind == KindClick {
		eventType = model.EventClicked
	}
	if err := tx.Messages.AppendEvents(ctx, token.OrgID, []model.Event{{
		ID: model.NewEventID(id), OrgID: token.OrgID, MessageID: message.ID, Type: eventType, Recipient: email,
		Detail: EventDetail(class, token.Kind, token.Link), OccurredAt: s.d.Clock.Now(),
	}}); err != nil {
		return "", err //nolint:wrapcheck // wrapped by record
	}
	return outcomeRecorded, nil
}

func (s *Service) count(ctx context.Context, kind Kind, class Class, outcome string) {
	name := "open"
	if kind == KindClick {
		name = "click"
	}
	s.events.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", name), attribute.String("class", string(class)),
		attribute.String("outcome", outcome)))
}

// normalizeHost lower-cases a Host header value and drops its port and
// trailing dot.
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if i := strings.LastIndexByte(h, ':'); i >= 0 && !strings.Contains(h[i:], "]") {
		h = h[:i]
	}
	return strings.TrimSuffix(h, ".")
}
