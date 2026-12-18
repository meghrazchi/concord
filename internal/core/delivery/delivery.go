// Package delivery is the "inline" ports.Dispatcher driver
// (CONCORD_DISPATCH_DRIVER=inline): Dispatch delivers the message in the
// calling goroutine instead of enqueueing it on NATS. It loads the message
// and its content, signs it with DKIM, hands it to the transport and records
// one event per recipient. It is used by the outbox relay in development,
// tests and small single-node installs.
//
// Messages submitted with a sandbox credential (concord_test_) never leave
// the process: magic recipients on sandbox.concord.dev produce their
// documented outcomes (docs/API.md §6) and every other recipient is reported
// delivered.
package delivery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/dkim"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
)

// Name is the driver name.
const Name = "inline"

// SandboxDomain hosts the magic sandbox recipients.
const SandboxDomain = "sandbox.concord.dev"

// ErrDeferred reports that at least one recipient was deferred; the outbox
// entry is kept and retried. It matches model.ErrUnavailable.
var ErrDeferred = fmt.Errorf("delivery: recipients deferred: %w", model.ErrUnavailable)

// ErrContentExpired reports that the message's content was purged by the
// body retention job (docs/COMPLIANCE.md §3) before every recipient was
// delivered, or is gone from the blob store. It matches model.ErrNotFound:
// a retry can never succeed, so the pending recipients are bounced with
// ContentExpiredDetail.
var ErrContentExpired = fmt.Errorf("delivery: message content expired before delivery: %w", model.ErrNotFound)

// ContentExpiredDetail is the detail of the bounce recorded for a
// recipient whose message content expired before delivery.
const ContentExpiredDetail = "message content expired before delivery"

// ErrNoUnsubscribe reports a marketing message without List-Unsubscribe
// headers while the platform's one-click headers are not configured
// (CONCORD_UNSUBSCRIBE_*): it never leaves the core (policy gate 10). It
// matches model.ErrInvalid, so the pending recipients are bounced with
// NoUnsubscribeDetail instead of retried.
var ErrNoUnsubscribe = fmt.Errorf("delivery: marketing message without one-click unsubscribe headers: %w", model.ErrInvalid)

// NoUnsubscribeDetail is the detail of the bounce recorded for a recipient
// of a message refused with ErrNoUnsubscribe.
const NoUnsubscribeDetail = "marketing message without one-click unsubscribe headers"

// Signer signs a message for its domain (dkim.Signer).
type Signer interface {
	// Sign returns the signed message.
	Sign(ctx context.Context, orgID model.OrgID, domain model.Domain, msg []byte) ([]byte, error)
}

// DomainReader reads sending domains.
type DomainReader interface {
	// GetDomain returns one domain of orgID.
	GetDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error)
}

// CredentialReader reads credentials.
type CredentialReader interface {
	// GetCredential returns one credential of orgID.
	GetCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID) (model.Credential, error)
}

// OrganizationReader reads organizations (the trust tier selects the IP
// pool).
type OrganizationReader interface {
	// GetOrganization returns the organization.
	GetOrganization(ctx context.Context, id model.OrgID) (model.Organization, error)
}

// SuppressionWriter records suppressions.
type SuppressionWriter interface {
	// AddSuppression stores an entry.
	AddSuppression(ctx context.Context, orgID model.OrgID, s model.Suppression) error
}

// Deps are the dispatcher's dependencies; all but Organizations and
// Contacts are required.
type Deps struct {
	// Messages reads messages and appends events.
	Messages ports.MessageStore
	// Domains resolves the signing domain.
	Domains DomainReader
	// Credentials tells sandbox messages apart.
	Credentials CredentialReader
	// Organizations, when set, supplies the trust tier passed to the
	// transport (pool selection); nil sends without it.
	Organizations OrganizationReader
	// Suppressions records hard bounces.
	Suppressions SuppressionWriter
	// Contacts, when set, moves the contact of a hard-bounced address to
	// bounced (contact.MoveForSuppression); nil leaves the contact book
	// alone.
	Contacts ports.ContactStore
	// Blobs holds message content.
	Blobs ports.BlobStore
	// Signer applies DKIM.
	Signer Signer
	// Transport sends live messages.
	Transport transport.Transport
	// IDs generates event and suppression IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational logs.
	Logger *slog.Logger
	// MaxMessageBytes bounds content reads; <= 0 means 26214400.
	MaxMessageBytes int64
	// AllowUnsigned sends live messages without DKIM when the domain has
	// no active key (development only; production fails closed).
	AllowUnsigned bool
	// Unsubscribe adds the platform's RFC 8058 one-click headers to
	// marketing mail that carries no List-Unsubscribe of its own; such a
	// message is then signed and sent once per recipient, each with its own
	// token. Nil refuses such messages with ErrNoUnsubscribe.
	Unsubscribe *unsubscribe.Headers
	// Tracking puts click and open tracking into the HTML of messages of
	// domains that turned it on (and of messages that did not opt out); such
	// a message is sent once per recipient, each copy with its own tokens,
	// and signed after the rewrite. Nil never rewrites.
	Tracking *tracking.Rewriter
	// Meter records concord_tx_e2e_duration_seconds; nil records nothing.
	Meter metric.Meter
}

// Dispatcher is the inline ports.Dispatcher.
type Dispatcher struct {
	d   Deps
	e2e metric.Float64Histogram
}

var _ ports.Dispatcher = (*Dispatcher)(nil)

// New validates deps and returns the dispatcher.
func New(deps Deps) (*Dispatcher, error) {
	if deps.Messages == nil || deps.Domains == nil || deps.Credentials == nil || deps.Suppressions == nil ||
		deps.Blobs == nil || deps.Signer == nil || deps.Transport == nil || deps.IDs == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("delivery: every dependency is required")
	}
	if deps.MaxMessageBytes <= 0 {
		deps.MaxMessageBytes = 26214400
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("delivery")
	}
	e2e, err := meter.Float64Histogram("concord_tx_e2e_duration_seconds", metric.WithUnit("s"),
		metric.WithDescription("Transactional messages from intake to the handoff to the next MTA (KumoMTA "+
			"injection, or the receiving server's acceptance with the smtp transport); retries after a "+
			"remote deferral and sandbox messages are not measured."))
	if err != nil {
		return nil, fmt.Errorf("delivery: metrics: %w", err)
	}
	return &Dispatcher{d: deps, e2e: e2e}, nil
}

// pending returns the recipients still waiting for delivery.
func pending(m *model.Message) []string {
	out, _ := pendingAt(m)
	return out
}

// pendingAt returns the recipients still waiting for delivery and their
// positions in m.Recipients.
func pendingAt(m *model.Message) (emails []string, positions []int) {
	for i, r := range m.Recipients {
		if r.Status.Pending() {
			emails = append(emails, r.Email)
			positions = append(positions, i)
		}
	}
	return emails, positions
}

// Dispatch implements ports.Dispatcher. It is idempotent per recipient:
// only queued or deferred recipients are attempted. Errors: ErrDeferred when
// a recipient was deferred; model.ErrUnavailable (wrapped) when the content,
// keys or transport are unavailable; model.ErrNotFound when the message or
// its credential is gone.
func (d *Dispatcher) Dispatch(ctx context.Context, orgID model.OrgID, id model.MessageID, _ model.Stream) error {
	events, err := d.attempt(ctx, orgID, id)
	if err != nil {
		return err
	}
	if deferred(events) {
		return ErrDeferred
	}
	return nil
}

// attempt delivers the pending recipients of one message and records one
// event per outcome; it returns the recorded events (none when nothing was
// pending).
func (d *Dispatcher) attempt(ctx context.Context, orgID model.OrgID, id model.MessageID) ([]model.Event, error) {
	message, err := d.d.Messages.GetMessage(ctx, orgID, id)
	if err != nil {
		return nil, fmt.Errorf("delivery: loading message: %w", err)
	}
	recipients := pending(&message)
	if len(recipients) == 0 {
		return nil, nil
	}
	// A message submitted without a credential (an OAuth access token, or
	// the platform's identity mail) is live: only sandbox keys make
	// sandbox messages.
	cred := model.Credential{Kind: model.CredentialLive}
	if message.CredentialID != "" {
		if cred, err = d.d.Credentials.GetCredential(ctx, orgID, message.CredentialID); err != nil {
			return nil, fmt.Errorf("delivery: loading credential: %w", err)
		}
	}
	content, err := d.load(ctx, &message)
	if err != nil {
		return nil, err
	}
	domain, err := d.d.Domains.GetDomain(ctx, message.OrgID, message.DomainID)
	if err != nil {
		return nil, fmt.Errorf("delivery: loading domain: %w", err)
	}
	sandbox := cred.Kind == model.CredentialTest
	events, err := d.send(ctx, &message, domain, content, recipients, sandbox)
	if err != nil {
		return nil, err
	}
	rctx, cancel := recordContext(ctx)
	defer cancel()
	if err := d.d.Messages.AppendEvents(rctx, orgID, events); err != nil {
		return nil, fmt.Errorf("delivery: appending events: %w", err)
	}
	if !sandbox {
		d.observeHandoff(ctx, &message, events)
	}
	return events, nil
}

// observeHandoff records the end-to-end time of a transactional message
// whose attempt handed at least one recipient to the next MTA (the SLI of
// the transactional end-to-end SLO, SECURITY_AND_OBSERVABILITY.md Part IV).
// A message any recipient of which a receiving server deferred before is
// not measured: its time is the remote retry schedule, not Concord's.
func (d *Dispatcher) observeHandoff(ctx context.Context, message *model.Message, events []model.Event) {
	if message.Stream != model.StreamTransactional || message.CreatedAt.IsZero() {
		return
	}
	for _, r := range message.Recipients {
		if r.Status == model.RecipientDeferred {
			return
		}
	}
	for i := range events {
		if events[i].Type == model.EventSent || events[i].Type == model.EventDelivered {
			d.e2e.Record(ctx, max(d.d.Clock.Now().Sub(message.CreatedAt), 0).Seconds())
			return
		}
	}
}

// send signs and hands over m to the pending recipients to and returns one
// event per outcome. Marketing mail without its own List-Unsubscribe is
// sent per recipient, each copy with its own one-click headers; sandbox
// mail is only signed and simulated.
func (d *Dispatcher) send(ctx context.Context, message *model.Message, domain model.Domain, content []byte,
	recipients []string, sandbox bool,
) ([]model.Event, error) {
	platformUnsubscribe := !sandbox && message.Stream == model.StreamMarketing && !unsubscribe.HasListUnsubscribe(content)
	if platformUnsubscribe && d.d.Unsubscribe == nil {
		return nil, ErrNoUnsubscribe
	}
	tracked := !sandbox && d.tracked(message, domain)
	switch {
	case platformUnsubscribe || tracked:
		return d.liveEach(ctx, message, domain, content, d.prepare(message, domain, platformUnsubscribe, tracked))
	case sandbox:
		if _, err := d.sign(ctx, message, domain, content, true); err != nil {
			return nil, err
		}
		return d.sandbox(ctx, message, recipients)
	default:
		signed, err := d.sign(ctx, message, domain, content, false)
		if err != nil {
			return nil, err
		}
		return d.live(ctx, message, domain.Name, signed)
	}
}

// tracked reports whether click and open tracking applies to message: the
// platform offers it, the domain turned it on and has its certificate, and
// the sender did not switch it off. Without a choice of its own, a marketing
// message is tracked and a transactional one is not.
func (d *Dispatcher) tracked(message *model.Message, domain model.Domain) bool {
	if d.d.Tracking == nil || !domain.TrackingEnabled || !domain.TrackingCertificateReady {
		return false
	}
	if message.Tracking != nil {
		return *message.Tracking
	}
	return message.Stream == model.StreamMarketing
}

// prepare returns the function that makes the copy of the message for the
// recipient at a position: the platform's one-click unsubscribe headers when
// the message has none of its own, then the tracking rewrite (so it can see
// the List-Unsubscribe URLs and leave them alone). A message the rewrite
// cannot change safely is sent as it is.
func (d *Dispatcher) prepare(message *model.Message, domain model.Domain, withUnsubscribe, withTracking bool) func(context.Context, []byte, int) ([]byte, error) {
	return func(ctx context.Context, msg []byte, position int) ([]byte, error) {
		var err error
		if withUnsubscribe {
			msg, err = d.d.Unsubscribe.Prepend(msg, unsubscribe.Token{
				OrgID: message.OrgID, MessageID: message.ID, Recipient: position, Stream: message.Stream,
			})
			if err != nil {
				return nil, fmt.Errorf("delivery: unsubscribe headers: %w", err)
			}
		}
		if !withTracking {
			return msg, nil
		}
		res, err := d.d.Tracking.Rewrite(ctx, msg, tracking.Target{
			OrgID: message.OrgID, MessageID: message.ID, Recipient: position, Host: tracking.Host(domain.Name),
		})
		if err != nil {
			return nil, fmt.Errorf("delivery: tracking: %w", err)
		}
		return res.Message, nil
	}
}

// recordReserve is the most of a caller's deadline kept back from the
// transport, so a send that completes still leaves time to record it.
const recordReserve = 10 * time.Second

// recordTimeout bounds recording the outcome of a send.
const recordTimeout = 10 * time.Second

// sendContext bounds the transport: it ends recordReserve (at most a
// quarter of the time left) before ctx's deadline.
func sendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	dl, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	reserve := min(recordReserve, time.Until(dl)/4)
	return context.WithDeadline(ctx, dl.Add(-reserve))
}

// recordContext detaches recording from the caller's cancellation: once the
// relay accepted a message its outcome must be stored even if the caller
// gave up meanwhile, or the next attempt sends it again.
func recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
}

// deferred reports whether a recipient ended the attempt deferred.
func deferred(events []model.Event) bool {
	for i := range events {
		if events[i].Type == model.EventDeferred && !hasLaterEvent(events, &events[i]) {
			return true
		}
	}
	return false
}

// hasLaterEvent reports whether another event for e's recipient follows it
// (the sandbox's deferred-then-delivered sequence).
func hasLaterEvent(events []model.Event, e *model.Event) bool {
	for i := range events {
		if events[i].Recipient == e.Recipient && events[i].OccurredAt.After(e.OccurredAt) {
			return true
		}
	}
	return false
}

// load reads m's content. Content that was purged, or that the blob store
// no longer has, is ErrContentExpired.
func (d *Dispatcher) load(ctx context.Context, m *model.Message) ([]byte, error) {
	if m.BlobKey == "" {
		if !m.BodyPurgedAt.IsZero() {
			return nil, ErrContentExpired
		}
		return nil, fmt.Errorf("delivery: message has no content: %w", model.ErrNotFound)
	}
	blob, err := d.d.Blobs.Get(ctx, m.OrgID, m.BlobKey)
	if errors.Is(err, model.ErrNotFound) {
		return nil, ErrContentExpired
	}
	if err != nil {
		return nil, fmt.Errorf("delivery: opening content: %w", err)
	}
	defer func() {
		if cerr := blob.Close(); cerr != nil {
			d.d.Logger.DebugContext(ctx, "closing message content failed", "error", cerr)
		}
	}()
	b, err := io.ReadAll(io.LimitReader(blob, d.d.MaxMessageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("delivery: reading content: %w: %w", model.ErrUnavailable, err)
	}
	if int64(len(b)) > d.d.MaxMessageBytes {
		return nil, fmt.Errorf("delivery: content larger than the limit: %w", model.ErrInvalid)
	}
	return b, nil
}

// sign returns content signed for the message's verified sending domain.
func (d *Dispatcher) sign(ctx context.Context, m *model.Message, domain model.Domain, content []byte, sandbox bool) ([]byte, error) {
	signed, err := d.d.Signer.Sign(ctx, m.OrgID, domain, content)
	switch {
	case err == nil:
		return signed, nil
	case errors.Is(err, dkim.ErrNoActiveKey) && (sandbox || d.d.AllowUnsigned):
		d.d.Logger.WarnContext(ctx, "sending without dkim signature",
			"message_id", string(m.ID), "domain_id", string(m.DomainID))
		return content, nil
	default:
		return nil, fmt.Errorf("delivery: dkim: %w", err)
	}
}

func (d *Dispatcher) event(m *model.Message, typ model.EventType, rcpt string, code int, detail string, at time.Time) (model.Event, error) {
	u, err := d.d.IDs.NewUUID()
	if err != nil {
		return model.Event{}, fmt.Errorf("delivery: event id: %w", err)
	}
	return model.Event{
		ID: model.NewEventID(u), OrgID: m.OrgID, MessageID: m.ID, Type: typ,
		Recipient: rcpt, SMTPCode: code, Detail: detail, OccurredAt: at,
	}, nil
}

var outcomeEvent = map[transport.Outcome]model.EventType{
	transport.OutcomeSent:     model.EventSent,
	transport.OutcomeDeferred: model.EventDeferred,
	transport.OutcomeBounced:  model.EventBounced,
}

// envelope returns the envelope of m's pending recipients.
func (d *Dispatcher) envelope(ctx context.Context, m *model.Message, domain string) (transport.Envelope, error) {
	to, positions := pendingAt(m)
	env := transport.Envelope{
		From: m.From, To: to, OrgID: m.OrgID, MessageID: m.ID, Stream: m.Stream, Positions: positions, Domain: domain,
	}
	if d.d.Organizations != nil {
		org, err := d.d.Organizations.GetOrganization(ctx, m.OrgID)
		if err != nil {
			return transport.Envelope{}, fmt.Errorf("delivery: loading organization: %w", err)
		}
		env.Tier = org.TrustTier
	}
	return env, nil
}

func (d *Dispatcher) live(ctx context.Context, message *model.Message, domain string, msg []byte) ([]model.Event, error) {
	env, err := d.envelope(ctx, message, domain)
	if err != nil {
		return nil, err
	}
	sctx, cancel := sendContext(ctx)
	results, err := d.d.Transport.Send(sctx, env, msg)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("delivery: transport: %w", err)
	}
	return d.record(ctx, message, results)
}

// transportDeferredDetail is the detail of the deferral recorded for the
// recipients a per-recipient send did not reach because the transport
// failed after earlier recipients of the same attempt were sent.
const transportDeferredDetail = "transport unavailable; retrying"

// liveEach sends a message once per pending recipient, each copy made by
// prepare for the recipient's position (the platform's one-click headers
// naming that recipient (RFC 8058), tracking links and pixel, or both) and
// signed with DKIM over the result. A
// transport or signing failure before the first send fails the attempt
// like live; after it, the recipients already sent are recorded and the
// rest are deferred, so a retry never sends a copy twice.
func (d *Dispatcher) liveEach(ctx context.Context, message *model.Message, domain model.Domain, content []byte,
	prepare func(context.Context, []byte, int) ([]byte, error),
) ([]model.Event, error) {
	env, err := d.envelope(ctx, message, domain.Name)
	if err != nil {
		return nil, err
	}
	sctx, cancel := sendContext(ctx)
	defer cancel()
	results := make([]transport.Result, 0, len(env.To))
	for i := range env.To {
		msg, err := prepare(ctx, content, env.Positions[i])
		if err != nil {
			return nil, err
		}
		signed, err := d.sign(ctx, message, domain, msg, false)
		if err == nil {
			one := env
			one.To, one.Positions = env.To[i:i+1], env.Positions[i:i+1]
			var rs []transport.Result
			if rs, err = d.d.Transport.Send(sctx, one, signed); err == nil {
				results = append(results, rs...)
				continue
			}
			err = fmt.Errorf("delivery: transport: %w", err)
		}
		if i == 0 {
			return nil, err
		}
		d.d.Logger.WarnContext(ctx, "per-recipient delivery interrupted; deferring the rest",
			"message_id", string(message.ID), "sent", i, "error", err)
		for _, rest := range env.To[i:] {
			results = append(results, transport.Result{Recipient: rest, Outcome: transport.OutcomeDeferred, Detail: transportDeferredDetail})
		}
		break
	}
	return d.record(ctx, message, results)
}

// record turns transport results into events and suppresses hard bounces.
func (d *Dispatcher) record(ctx context.Context, message *model.Message, results []transport.Result) ([]model.Event, error) {
	ctx, cancel := recordContext(ctx)
	defer cancel()
	now := d.d.Clock.Now()
	events := make([]model.Event, 0, len(results))
	for _, r := range results {
		detail := strings.TrimSpace(r.Enhanced + " " + r.Detail)
		e, err := d.event(message, outcomeEvent[r.Outcome], r.Recipient, r.Code, detail, now)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
		if r.HardBounce() {
			d.suppress(ctx, message.OrgID, r.Recipient, "hard bounce "+r.Enhanced, now)
		}
	}
	return events, nil
}

// suppress records a hard bounce; failures are logged, not fatal (the next
// bounce records it again).
func (d *Dispatcher) suppress(ctx context.Context, orgID model.OrgID, email, detail string, now time.Time) {
	u, err := d.d.IDs.NewUUID()
	entry := model.Suppression{
		ID: model.NewSuppressionID(u), OrgID: orgID, Email: email, Reason: model.SuppressHardBounce,
		Stream: model.StreamAll, Detail: detail, CreatedAt: now,
	}
	if err == nil {
		err = d.d.Suppressions.AddSuppression(ctx, orgID, entry)
	}
	if err != nil && !errors.Is(err, model.ErrConflict) {
		d.d.Logger.WarnContext(ctx, "recording hard bounce suppression failed",
			"org_id", string(orgID), "error", err)
		return
	}
	// The contact follows the suppression, also when the entry already
	// existed (a contact added since may still be pending or subscribed).
	if err := contact.MoveForSuppression(ctx, d.d.Contacts, &entry); err != nil {
		d.d.Logger.WarnContext(ctx, "moving the contact of a bounced address failed",
			"org_id", string(orgID), "error", err)
	}
}

// sandboxStep is one scripted event of a magic recipient.
type sandboxStep struct {
	typ    model.EventType
	code   int
	detail string
}

var sandboxScript = map[string][]sandboxStep{
	"bounce":    {{model.EventBounced, 550, "5.1.1 sandbox: hard bounce"}},
	"defer":     {{model.EventDeferred, 451, "4.2.0 sandbox: deferred"}, {model.EventDelivered, 250, "2.0.0 sandbox: delivered"}},
	"complaint": {{model.EventDelivered, 250, "2.0.0 sandbox: delivered"}, {model.EventComplained, 0, "sandbox: complaint"}},
}

var sandboxDelivered = []sandboxStep{{model.EventDelivered, 250, "2.0.0 sandbox: delivered"}}

func (d *Dispatcher) sandbox(ctx context.Context, message *model.Message, to []string) ([]model.Event, error) {
	now := d.d.Clock.Now()
	var events []model.Event
	for _, rcpt := range to {
		steps := sandboxDelivered
		local, domain, _ := strings.Cut(strings.ToLower(rcpt), "@")
		if domain == SandboxDomain {
			if s, ok := sandboxScript[local]; ok {
				steps = s
			}
		}
		for i, st := range steps {
			e, err := d.event(message, st.typ, rcpt, st.code, st.detail, now.Add(time.Duration(i)*time.Millisecond))
			if err != nil {
				return nil, err
			}
			events = append(events, e)
		}
		if domain == SandboxDomain && local == "bounce" {
			d.suppress(ctx, message.OrgID, rcpt, "sandbox", now)
		}
	}
	return events, nil
}

// retryDetail formats the detail of the final bounce after exhausted retries.
func retryDetail(attempts int) string {
	return "delivery retries exhausted after " + strconv.Itoa(attempts) + " attempts"
}

// GiveUpDetail is the detail of the bounces recorded when delivery of a
// message is abandoned after attempts because of err (the last attempt's
// error).
func GiveUpDetail(err error, attempts int) string {
	if errors.Is(err, ErrContentExpired) {
		return ContentExpiredDetail
	}
	if errors.Is(err, ErrNoUnsubscribe) {
		return NoUnsubscribeDetail
	}
	return retryDetail(attempts)
}

// ExhaustedEvents returns bounced events for every recipient of m that is
// still queued or deferred, with the detail of exhausted retries.
func ExhaustedEvents(m *model.Message, ids ports.IDGenerator, now time.Time, attempts int) ([]model.Event, error) {
	return AbandonedEvents(m, ids, now, retryDetail(attempts))
}

// AbandonedEvents returns bounced events with detail for every recipient of
// m that is still queued or deferred; the outbox relay and Deliver record
// them when they give up (detail from GiveUpDetail).
func AbandonedEvents(m *model.Message, ids ports.IDGenerator, now time.Time, detail string) ([]model.Event, error) {
	d := &Dispatcher{d: Deps{IDs: ids}}
	to := pending(m)
	events := make([]model.Event, 0, len(to))
	for _, rcpt := range to {
		e, err := d.event(m, model.EventBounced, rcpt, 0, detail, now)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, nil
}
