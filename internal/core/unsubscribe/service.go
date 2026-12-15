package unsubscribe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ActionUnsubscribe is the audit action of a recorded unsubscription.
const ActionUnsubscribe = "suppression.unsubscribe"

// Detail is the detail of the suppression and of the message event.
const Detail = "one-click unsubscribe (RFC 8058)"

// requestIDRE matches the request IDs the audit log accepts.
var requestIDRE = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)

// errUnknown is the single answer for every token that cannot be acted on:
// malformed, forged, from a dropped secret, or naming a message or
// recipient that does not exist (any more). It matches model.ErrNotFound,
// so callers cannot tell a forged token from a stale one.
var errUnknown = fmt.Errorf("unsubscribe: unknown token: %w", model.ErrNotFound)

// Deps are the service's dependencies; all but Meter are required.
type Deps struct {
	// Tx runs the tenant transaction of an unsubscription.
	Tx ports.Transactor
	// Codec opens tokens.
	Codec *Codec
	// IDs generates suppression and event IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records the unsubscription.
	Audit *audit.Recorder
	// Logger receives operational logs (never addresses or tokens).
	Logger *slog.Logger
	// Meter records outcomes; nil records nothing.
	Meter metric.Meter
}

// Service is the one-click unsubscribe use case. It is safe for concurrent
// use.
type Service struct {
	d        Deps
	outcomes metric.Int64Counter
}

// NewService validates deps and returns the service.
func NewService(deps Deps) (*Service, error) {
	if deps.Tx == nil || deps.Codec == nil || deps.IDs == nil || deps.Clock == nil || deps.Audit == nil || deps.Logger == nil {
		return nil, errors.New("unsubscribe: every dependency except Meter is required")
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("unsubscribe")
	}
	c, err := meter.Int64Counter("concord_unsubscribe_requests_total",
		metric.WithDescription("One-click unsubscribe requests by operation (check, unsubscribe) and outcome (valid, recorded, already, unknown, error)."))
	if err != nil {
		return nil, fmt.Errorf("unsubscribe: metrics: %w", err)
	}
	return &Service{d: deps, outcomes: c}, nil
}

func (s *Service) count(ctx context.Context, op, outcome string) {
	s.outcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", op), attribute.String("outcome", outcome)))
}

func (s *Service) open(token string) (Token, error) {
	if len(token) > MaxTokenBytes {
		return Token{}, errUnknown
	}
	t, err := s.d.Codec.Decode(token)
	if err != nil {
		return Token{}, errUnknown
	}
	return t, nil
}

// Check verifies a token without reading or writing anything (the
// confirmation page that link scanners prefetch). Errors: model.ErrNotFound
// for every invalid token.
func (s *Service) Check(ctx context.Context, token string) error {
	if _, err := s.open(token); err != nil {
		s.count(ctx, "check", "unknown")
		return err
	}
	s.count(ctx, "check", "valid")
	return nil
}

// Unsubscribe suppresses the recipient a token names for the token's stream
// (reason unsubscribed) and, the first time, records an "unsubscribed"
// message event (which enqueues the email.unsubscribed webhook through the
// fan-out) and an audit event, all in one tenant transaction. It returns
// already=true when the recipient was suppressed for that stream before
// (a repeated request or an earlier suppression); nothing is written then.
// requestID, when set, is recorded in the audit event. Errors:
// model.ErrNotFound for an invalid token or a message or recipient that no
// longer exists; model.ErrInvalid for a malformed requestID; store errors
// (model.ErrUnavailable), after which the request may be retried.
func (s *Service) Unsubscribe(ctx context.Context, token, requestID string) (already bool, err error) {
	if requestID != "" && !requestIDRE.MatchString(requestID) {
		return false, model.Invalid("request_id", "must be 1-128 printable ASCII characters")
	}
	decoded, err := s.open(token)
	if err != nil {
		s.count(ctx, "unsubscribe", "unknown")
		return false, err
	}
	err = s.d.Tx.InTenantTx(ctx, decoded.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		already, err = s.record(ctx, tx, decoded, requestID)
		return err
	})
	switch {
	case errors.Is(err, model.ErrNotFound):
		s.count(ctx, "unsubscribe", "unknown")
		return false, errUnknown
	case err != nil:
		s.count(ctx, "unsubscribe", "error")
		return false, fmt.Errorf("unsubscribe: recording: %w", err)
	case already:
		s.count(ctx, "unsubscribe", "already")
	default:
		s.count(ctx, "unsubscribe", "recorded")
		s.d.Logger.InfoContext(ctx, "recipient unsubscribed", "org_id", string(decoded.OrgID),
			"message_id", string(decoded.MessageID), "stream", string(decoded.Stream))
	}
	return already, nil
}

func (s *Service) record(ctx context.Context, tx ports.Stores, token Token, requestID string) (bool, error) {
	message, err := tx.Messages.GetMessage(ctx, token.OrgID, token.MessageID)
	if err != nil {
		return false, err //nolint:wrapcheck // wrapped by Unsubscribe
	}
	if token.Recipient >= len(message.Recipients) {
		return false, errUnknown
	}
	email := message.Recipients[token.Recipient].Email
	_, err = tx.Suppressions.FindSuppression(ctx, token.OrgID, email, token.Stream)
	switch {
	case err == nil:
		return true, nil
	case !errors.Is(err, model.ErrNotFound):
		return false, err //nolint:wrapcheck // wrapped by Unsubscribe
	}
	now := s.d.Clock.Now()
	sid, err := s.d.IDs.NewUUID()
	if err != nil {
		return false, fmt.Errorf("suppression id: %w", err)
	}
	err = tx.Suppressions.AddSuppression(ctx, token.OrgID, model.Suppression{
		ID: model.NewSuppressionID(sid), OrgID: token.OrgID, Email: email, Reason: model.SuppressUnsubscribed,
		Stream: token.Stream, Detail: Detail, CreatedAt: now,
	})
	if errors.Is(err, model.ErrConflict) {
		// A concurrent request for the same recipient won the race.
		return true, nil
	}
	if err != nil {
		return false, err //nolint:wrapcheck // wrapped by Unsubscribe
	}
	if token.Stream == model.StreamMarketing && tx.Contacts != nil {
		// The contact book follows the list: a contact of this address is
		// no longer subscribed. An unknown address changes nothing.
		if _, err := tx.Contacts.SetContactStatusByEmail(ctx, token.OrgID, email, model.ContactUnsubscribed, now); err != nil {
			return false, err //nolint:wrapcheck // wrapped by Unsubscribe
		}
	}
	eid, err := s.d.IDs.NewUUID()
	if err != nil {
		return false, fmt.Errorf("event id: %w", err)
	}
	if err := tx.Messages.AppendEvents(ctx, token.OrgID, []model.Event{{
		ID: model.NewEventID(eid), OrgID: token.OrgID, MessageID: message.ID, Type: model.EventUnsubscribed,
		Recipient: email, Detail: Detail, OccurredAt: now,
	}}); err != nil {
		return false, err //nolint:wrapcheck // wrapped by Unsubscribe
	}
	if _, err := s.d.Audit.RecordSystem(ctx, tx.Audit, token.OrgID, audit.Entry{
		Action: ActionUnsubscribe, RequestID: requestID,
	}); err != nil {
		return false, err //nolint:wrapcheck // wrapped by Unsubscribe
	}
	return false, nil
}
