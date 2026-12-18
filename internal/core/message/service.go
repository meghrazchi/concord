// Package message is the Mail Core sending use case: it validates structured
// (SendMessage) and raw (SubmitMessage) messages, runs the policy gates,
// assembles MIME, stores the content in the BlobStore and, in one tenant
// transaction, writes the ledger entry, its first events, the outbox entry
// and the idempotency completion. Delivery happens asynchronously (outbox
// relay and Dispatcher).
package message

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Operation is the idempotency scope of SendMessage and SubmitMessage.
const Operation = "message.send"

// BlobKey returns the BlobStore key of a message's content.
func BlobKey(id model.MessageID) string { return "mime/" + string(id) + ".eml" }

// Evaluator runs the policy gates (policy.Engine).
type Evaluator interface {
	// Evaluate returns the decision or a refusal.
	Evaluate(ctx context.Context, in policy.Input) (policy.Decision, error)
}

// AuthorizeFunc returns the request's principal and checks that it holds
// every scope (rpc.RequirePrincipal). Errors: model.ErrUnauthenticated,
// model.ErrPermissionDenied.
type AuthorizeFunc func(ctx context.Context, scopes ...model.Scope) (model.Principal, error)

// Deps are the service's dependencies. Notify and Lint are optional;
// everything else is required.
type Deps struct {
	// Authorize reads the authenticated principal from the context; wire
	// rpc.RequirePrincipal (injected to avoid an import cycle with the RPC
	// handlers).
	Authorize AuthorizeFunc
	// Messages reads the ledger (GetMessage, ListMessageEvents).
	Messages ports.MessageStore
	// Idempotency reserves and releases keys outside the transaction.
	Idempotency ports.IdempotencyStore
	// Transactor runs the intake transaction.
	Transactor ports.Transactor
	// Blobs stores message content.
	Blobs ports.BlobStore
	// Policy evaluates the gates.
	Policy Evaluator
	// IDs generates message and event IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational logs (never message content).
	Logger *slog.Logger
	// MaxMessageBytes is the largest message accepted
	// (CONCORD_MAX_MESSAGE_BYTES); <= 0 means DefaultMaxMessage.
	MaxMessageBytes int64
	// Notify, when set, is called after a message is committed to wake the
	// outbox relay.
	Notify func()
	// Lint, when set, serves LintMessage (wire the policy engine).
	Lint ContentLinter
	// Templates, when set, serves sends by template_slug (wire the
	// template service). Without it such a send is unavailable.
	Templates TemplateRenderer
}

// Service implements the MessageService use cases.
type Service struct {
	d Deps

	// senders and orgs serve RelayMessage (see EnableRelay).
	senders SenderDirectory
	orgs    OrganizationReader
}

// NewService validates deps and returns the service.
func NewService(d Deps) (*Service, error) {
	if d.Authorize == nil || d.Messages == nil || d.Idempotency == nil || d.Transactor == nil || d.Blobs == nil ||
		d.Policy == nil || d.IDs == nil || d.Clock == nil || d.Logger == nil {
		return nil, errors.New("message: every dependency except Notify and Lint is required")
	}
	if d.MaxMessageBytes <= 0 {
		d.MaxMessageBytes = DefaultMaxMessage
	}
	return &Service{d: d}, nil
}

// MaxMessageBytes returns the configured size limit.
func (s *Service) MaxMessageBytes() int64 { return s.d.MaxMessageBytes }

// RecipientResult is the intake decision for one recipient.
type RecipientResult struct {
	// Email is the normalized address.
	Email string `json:"email"`
	// Status is queued, suppressed or rejected.
	Status model.RecipientStatus `json:"status"`
	// Reason is empty when queued.
	Reason reason.Reason `json:"reason,omitempty"`
}

// Result is the outcome of an accepted message.
type Result struct {
	// MessageID is the new message.
	MessageID model.MessageID `json:"message_id"`
	// Recipients holds one result per recipient, in request order.
	Recipients []RecipientResult `json:"recipients"`
}

// intake is the channel-independent part of an accepted request.
type intake struct {
	principal  model.Principal
	source     model.MessageSource
	stream     model.Stream
	key        string
	hash       model.RequestHash
	from       string // ledger and envelope sender
	recipients []recipient
	subject    string
	tags       []string
	tracking   *bool
	policy     policy.Input // without Content
	content    func(id model.MessageID, now time.Time) []byte
}

func hashOf(v any) (model.RequestHash, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return model.RequestHash{}, fmt.Errorf("message: hashing request: %w", err)
	}
	return sha256.Sum256(b), nil
}

// sourceFor derives the source from the credential kind.
func sourceFor(p model.Principal, raw bool) model.MessageSource {
	switch {
	case raw:
		return model.SourceSMTP
	case p.Kind == model.CredentialMCP:
		return model.SourceMCP
	default:
		return model.SourceREST
	}
}

type canonicalSend struct {
	FromName string   `json:"from_name"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	Cc       []string `json:"cc"`
	Bcc      []string `json:"bcc"`
	Subject  string   `json:"subject"`
	Text     string   `json:"text"`
	HTML     string   `json:"html"`
	Headers  []Header `json:"headers"`
	Tags     []string `json:"tags"`
	Stream   string   `json:"stream"`
	Tracking *bool    `json:"tracking,omitempty"`
	// Template and Variables stand for the rendered subject and bodies of a
	// send by template, so replaying a key does not depend on which version
	// is published when the retry arrives.
	Template  string         `json:"template,omitempty"`
	Variables map[string]any `json:"variables,omitempty"`
}

// SendMessage accepts a structured message. It requires the stream's scope
// (send:tx or send:mkt).
func (s *Service) SendMessage(ctx context.Context, req *SendRequest) (Result, error) {
	stream, err := normalizeStream(req.Stream)
	if err != nil {
		return Result{}, err
	}
	principal, err := s.d.Authorize(ctx, model.StreamScope(stream))
	if err != nil {
		return Result{}, err
	}
	return s.send(ctx, principal, sourceFor(principal, false), req)
}

// send composes req and runs the idempotent intake for principal through
// source. It is the one path of SendMessage and SendScheduled, so both pass
// every policy gate; a send by template is rendered here first.
func (s *Service) send(ctx context.Context, principal model.Principal, source model.MessageSource, req *SendRequest) (Result, error) {
	composing := req
	if req.TemplateSlug != "" {
		stream, err := normalizeStream(req.Stream)
		if err != nil {
			return Result{}, err
		}
		if composing, err = s.renderTemplate(ctx, principal, stream, req); err != nil {
			return Result{}, err
		}
	}
	draft, err := compose(composing)
	if err != nil {
		return Result{}, err
	}
	canonical := canonicalSend{
		FromName: draft.fromName, From: draft.from, To: draft.addresses(model.RecipientTo), Cc: draft.addresses(model.RecipientCc),
		Bcc: draft.addresses(model.RecipientBcc), Subject: draft.subject, Text: draft.text, HTML: draft.html,
		Headers: draft.headers, Tags: draft.tags, Stream: string(draft.stream), Tracking: draft.tracking,
	}
	if req.TemplateSlug != "" {
		canonical.Subject, canonical.Text, canonical.HTML = "", "", ""
		canonical.Template, canonical.Variables = req.TemplateSlug, req.Variables
	}
	hash, err := hashOf(canonical)
	if err != nil {
		return Result{}, err
	}
	in := intake{
		principal: principal, source: source, stream: draft.stream, key: req.IdempotencyKey, hash: hash,
		from: draft.from, recipients: draft.recipients, subject: draft.subject, tags: draft.tags, tracking: draft.tracking,
		policy: policy.Input{
			Principal: principal, Stream: draft.stream, From: draft.from,
			ListUnsubscribe: draft.header("List-Unsubscribe"), ListUnsubscribePost: draft.header("List-Unsubscribe-Post"),
		},
		content: func(id model.MessageID, now time.Time) []byte { return buildMIME(draft, id, now) },
	}
	return s.accept(ctx, &in)
}

// renderTemplate returns req with the subject and bodies of its template
// rendered. The caller is already authorized for the stream; the result
// goes through the same validation and policy gates as any other message.
func (s *Service) renderTemplate(ctx context.Context, principal model.Principal, stream model.Stream, req *SendRequest) (*SendRequest, error) {
	if s.d.Templates == nil {
		return nil, fmt.Errorf("message: sending with a template is not configured: %w", model.ErrUnavailable)
	}
	if req.Subject != "" || req.Text != "" || req.HTML != "" {
		return nil, model.Invalid("template_slug", "give template_slug with variables, or subject with text and html, not both")
	}
	rendered, err := s.d.Templates.RenderForSend(ctx, principal.OrgID, stream, req.TemplateSlug, req.Variables)
	if err != nil {
		return nil, fmt.Errorf("message: template: %w", err)
	}
	withContent := *req
	withContent.Subject, withContent.Text, withContent.HTML = rendered.Subject, rendered.Text, rendered.HTML
	return &withContent, nil
}

// GetMessage returns a message of the caller's organization (scope
// send:read). Errors: NOT_FOUND, also for another tenant's message.
func (s *Service) GetMessage(ctx context.Context, id string) (model.Message, error) {
	p, err := s.d.Authorize(ctx, model.ScopeSendRead)
	if err != nil {
		return model.Message{}, err
	}
	mid, err := model.ParseMessageID(id)
	if err != nil {
		return model.Message{}, fmt.Errorf("message: %w", err)
	}
	m, err := s.d.Messages.GetMessage(ctx, p.OrgID, mid)
	if err != nil {
		return model.Message{}, fmt.Errorf("message: get: %w", err)
	}
	return m, nil
}

// ListMessageEvents returns a page of a message's events, oldest first
// (scope send:read).
func (s *Service) ListMessageEvents(ctx context.Context, id string, page model.PageRequest) (model.Page[model.Event], error) {
	p, err := s.d.Authorize(ctx, model.ScopeSendRead)
	if err != nil {
		return model.Page[model.Event]{}, err
	}
	mid, err := model.ParseMessageID(id)
	if err != nil {
		return model.Page[model.Event]{}, fmt.Errorf("message: %w", err)
	}
	events, err := s.d.Messages.ListMessageEvents(ctx, p.OrgID, mid, page)
	if err != nil {
		return model.Page[model.Event]{}, fmt.Errorf("message: list events: %w", err)
	}
	return events, nil
}

// accept runs the idempotent intake: reserve, process, release on failure.
func (s *Service) accept(ctx context.Context, in *intake) (Result, error) {
	now := s.d.Clock.Now()
	orgID := in.principal.OrgID
	rec, reserved, err := s.d.Idempotency.Reserve(ctx, orgID, Operation, in.key, in.hash, now, model.IdempotencyLease)
	if err != nil {
		if errors.Is(err, model.ErrIdempotencyConflict) || errors.Is(err, model.ErrInvalid) {
			return Result{}, fmt.Errorf("message: idempotency: %w", err)
		}
		return Result{}, fmt.Errorf("message: idempotency reserve: %w: %w", model.ErrUnavailable, err)
	}
	if !reserved {
		return replay(rec)
	}
	res, err := s.process(ctx, in, rec)
	if err != nil {
		// Release with a context that survives the caller's cancellation.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if rerr := s.d.Idempotency.Release(rctx, orgID, rec); rerr != nil && !errors.Is(rerr, model.ErrNotFound) {
			s.d.Logger.WarnContext(ctx, "idempotency release failed", "org_id", string(orgID), "error", rerr)
		}
		return Result{}, err
	}
	return res, nil
}

// replay returns the stored response of a completed request, or a retryable
// refusal while the original request is still running.
func replay(rec model.IdempotencyRecord) (Result, error) {
	if rec.State != model.IdempotencyCompleted {
		return Result{}, &model.RejectionError{
			Reason:   reason.Unavailable,
			Message:  "a request with this idempotency key is still in progress; retry shortly",
			Metadata: map[string]string{"retry_after": "1"},
		}
	}
	var res Result
	if err := json.Unmarshal(rec.Response, &res); err != nil {
		return Result{}, fmt.Errorf("message: decoding stored response: %w", err)
	}
	return res, nil
}

func newEventID(ids ports.IDGenerator) (model.EventID, error) {
	u, err := ids.NewUUID()
	if err != nil {
		return "", fmt.Errorf("message: event id: %w", err)
	}
	return model.NewEventID(u), nil
}

func (s *Service) process(ctx context.Context, in *intake, rec model.IdempotencyRecord) (Result, error) {
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return Result{}, fmt.Errorf("message: id: %w", err)
	}
	id := model.NewMessageID(u)
	now := s.d.Clock.Now()
	content := in.content(id, now)
	if int64(len(content)) > s.d.MaxMessageBytes {
		return Result{}, tooLarge(s.d.MaxMessageBytes)
	}
	pin := in.policy
	pin.Recipients = make([]string, len(in.recipients))
	for i, r := range in.recipients {
		pin.Recipients[i] = r.email
	}
	pin.Content = content
	decision, err := s.d.Policy.Evaluate(ctx, pin)
	if err != nil {
		return Result{}, fmt.Errorf("message: policy: %w", err)
	}
	if decision.AcceptedCount() == 0 {
		first := decision.Recipients[0]
		return Result{}, &model.RejectionError{
			Reason:  first.Reason,
			Message: "no recipient can receive this message; the first was refused with " + string(first.Reason),
		}
	}
	if in.tracking != nil && *in.tracking && !decision.Domain.TrackingEnabled {
		return Result{}, &model.RejectionError{
			Reason: reason.TrackingNotReady,
			Message: "tracking was requested but the sending domain has not turned click and open tracking on; " +
				"turn it on for the domain (tracking_enabled) or send with tracking false",
		}
	}
	key := BlobKey(id)
	if _, err := s.d.Blobs.Put(ctx, in.principal.OrgID, key, bytesReader(content), s.d.MaxMessageBytes); err != nil {
		return Result{}, fmt.Errorf("message: storing content: %w", err)
	}
	res, err := s.commit(ctx, in, rec, id, now, decision, int64(len(content)))
	if err != nil {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if derr := s.d.Blobs.Delete(dctx, in.principal.OrgID, key); derr != nil {
			s.d.Logger.WarnContext(ctx, "orphaned message blob", "message_id", string(id), "error", derr)
		}
		return Result{}, err
	}
	if len(decision.Warnings) > 0 {
		// Content rule codes, never content (docs/DELIVERABILITY.md §3).
		s.d.Logger.InfoContext(ctx, "message accepted with policy warnings", "org_id", string(in.principal.OrgID),
			"message_id", string(id), "domain_id", string(decision.Domain.ID), "warnings", decision.Warnings,
			"content_rules", decision.ContentRules)
	}
	if s.d.Notify != nil {
		s.d.Notify()
	}
	return res, nil
}

func tooLarge(limit int64) error {
	return &model.RejectionError{
		Reason:   reason.MessageTooLarge,
		Message:  fmt.Sprintf("the message exceeds the size limit of %d bytes", limit),
		Metadata: map[string]string{"limit_bytes": strconv.FormatInt(limit, 10)},
	}
}

// ledger builds the message row and its first events from the decision.
func (s *Service) ledger(in *intake, id model.MessageID, now time.Time, decision policy.Decision, size int64) (model.Message, []model.Event, Result, error) {
	subject := sha256.Sum256([]byte(in.subject))
	message := model.Message{
		ID: id, OrgID: in.principal.OrgID, DomainID: decision.Domain.ID, CredentialID: in.principal.CredentialID,
		Stream: in.stream, Source: in.source, IdempotencyKey: in.key, From: in.from,
		SubjectSHA256: subject[:], Tags: in.tags, SizeBytes: size, BlobKey: BlobKey(id), Tracking: in.tracking, CreatedAt: now,
		Recipients: make([]model.Recipient, len(in.recipients)),
	}
	events := make([]model.Event, len(in.recipients))
	res := Result{MessageID: id, Recipients: make([]RecipientResult, len(in.recipients))}
	for i, recipient := range in.recipients {
		status, eventType := model.RecipientQueued, model.EventQueued
		why := decision.Recipients[i].Reason
		switch why {
		case "":
		case reason.Suppressed:
			status, eventType = model.RecipientSuppressed, model.EventSuppressed
		default:
			status, eventType = model.RecipientRejected, model.EventRejected
		}
		eid, err := newEventID(s.d.IDs)
		if err != nil {
			return model.Message{}, nil, Result{}, err
		}
		message.Recipients[i] = model.Recipient{Email: recipient.email, Type: recipient.typ, Status: status, LastEventAt: now}
		events[i] = model.Event{
			ID: eid, OrgID: message.OrgID, MessageID: id, Type: eventType, Recipient: recipient.email,
			Detail: string(why), OccurredAt: now,
		}
		res.Recipients[i] = RecipientResult{Email: recipient.email, Status: status, Reason: why}
	}
	return message, events, res, nil
}

// commit writes the ledger, events, outbox entry and idempotency completion
// atomically.
func (s *Service) commit(ctx context.Context, in *intake, rec model.IdempotencyRecord, id model.MessageID, now time.Time, d policy.Decision, size int64) (Result, error) {
	m, events, res, err := s.ledger(in, id, now, d, size)
	if err != nil {
		return Result{}, err
	}
	response, err := json.Marshal(res)
	if err != nil {
		return Result{}, fmt.Errorf("message: encoding response: %w", err)
	}
	orgID := in.principal.OrgID
	err = s.d.Transactor.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Messages.CreateMessage(ctx, orgID, m); err != nil {
			return fmt.Errorf("create message: %w", err)
		}
		if err := tx.Messages.AppendEvents(ctx, orgID, events); err != nil {
			return fmt.Errorf("append events: %w", err)
		}
		if err := tx.Outbox.Enqueue(ctx, orgID, model.OutboxEntry{OrgID: orgID, MessageID: id, Stream: in.stream, CreatedAt: now}); err != nil {
			return fmt.Errorf("enqueue: %w", err)
		}
		if err := tx.Idempotency.Complete(ctx, orgID, rec, string(id), response, s.d.Clock.Now(), model.IdempotencyTTL); err != nil {
			return fmt.Errorf("complete idempotency: %w", err)
		}
		return nil
	})
	if err != nil {
		return Result{}, fmt.Errorf("message: intake transaction: %w", err)
	}
	return res, nil
}
