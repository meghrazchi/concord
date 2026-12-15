// Package deliveryresult records what the outbound MTA reports after a
// message left the core (docs/DELIVERABILITY.md §4.4): deliveries,
// deferrals, bounces, expirations and feedback-loop complaints arrive from
// KumoMTA's log hook through concord-worker and DeliveryEventService.
//
// Every result is attributed from its signed VERP return path alone
// (internal/core/verp): the token names the organization, the message and
// the recipient's position, and the reported recipient must match it. All
// results of one organization are recorded in one tenant transaction:
// message events (which also enqueue customer webhooks through the fan-out),
// the tenant suppression of hard-bounced and complaining recipients. Invalid
// addresses (RFC 3463 X.1.x hard bounces) are then suppressed platform-wide,
// outside the tenant transaction, as the platform store requires.
//
// After the commit, the new outcomes are counted into the reputation
// windows (Observer): the circuit breakers and the warmup decisions read
// them. That step runs off the send path and never fails the batch; a
// failure only undercounts and is logged and counted by the observer.
//
// Recording is idempotent: event and suppression IDs are derived from the
// result's source key, events already in the timeline are skipped, and an
// existing suppression is left alone, so the MTA may redeliver a batch.
package deliveryresult

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/bounce"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/core/verp"
)

// Limits.
const (
	// MaxBatch bounds one Record call.
	MaxBatch = 500
	// MaxEventKey bounds Result.EventKey.
	MaxEventKey = 200
	// maxKnownPages bounds the timeline read used to skip known events.
	maxKnownPages = 20
)

// Kind is the kind of an MTA log record.
type Kind string

// Kinds (KumoMTA record types).
const (
	KindDelivered        Kind = "delivered"
	KindTransientFailure Kind = "transient_failure"
	KindBounce           Kind = "bounce"
	KindExpiration       Kind = "expiration"
	KindFeedback         Kind = "feedback"
)

// Result is one MTA log record.
type Result struct {
	// EventKey identifies the record at its source (de-duplication).
	EventKey string
	// Kind is the record kind.
	Kind Kind
	// ReturnPath is the VERP envelope sender.
	ReturnPath string
	// Recipient is the reported recipient (cross-checked).
	Recipient string
	// SMTPCode is the receiving server's reply code; 0 when none.
	SMTPCode int
	// Enhanced is the RFC 3463 status code when reported separately.
	Enhanced string
	// Diagnostic is the reply text.
	Diagnostic string
	// FeedbackType is the ARF feedback type of a feedback record.
	FeedbackType string
	// OccurredAt is when the MTA recorded it; zero means now.
	OccurredAt time.Time
}

// Summary counts what happened to a batch.
type Summary struct {
	// Recorded results are in the timeline (including redelivered ones).
	Recorded int
	// Rejected results could not be attributed and were dropped.
	Rejected int
	// Ignored results carry no delivery state.
	Ignored int
}

// Observer counts delivery outcomes into the reputation windows
// (reputation.Service).
type Observer interface {
	// Observe counts the outcomes and re-evaluates the breakers.
	Observe(ctx context.Context, obs []reputation.Observation) error
}

// Deps are the service's dependencies; all but Meter and Observer are
// required.
type Deps struct {
	// Tx runs the per-organization transaction.
	Tx ports.Transactor
	// Suppressions writes platform-wide suppressions (outside a tenant
	// transaction).
	Suppressions ports.SuppressionStore
	// Codec verifies VERP return paths.
	Codec *verp.Codec
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational logs (never addresses).
	Logger *slog.Logger
	// Meter records results and bounce classes; nil records nothing.
	Meter metric.Meter
	// Observer receives the new outcomes after each commit; nil counts
	// nothing.
	Observer Observer
}

// Service records delivery results.
type Service struct {
	d       Deps
	results metric.Int64Counter
	bounces metric.Int64Counter
	isp     metric.Int64Counter
}

// New validates deps and returns the service.
func New(deps Deps) (*Service, error) {
	if deps.Tx == nil || deps.Suppressions == nil || deps.Codec == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("deliveryresult: every dependency is required")
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("deliveryresult")
	}
	results, err := meter.Int64Counter("concord_delivery_results_total",
		metric.WithDescription("MTA delivery results by kind and outcome (recorded, duplicate, rejected, ignored)."))
	if err != nil {
		return nil, fmt.Errorf("deliveryresult: metrics: %w", err)
	}
	bounces, err := meter.Int64Counter("concord_bounces_total",
		metric.WithDescription("Classified bounces by class (hard, soft, block, policy) and kind."))
	if err != nil {
		return nil, fmt.Errorf("deliveryresult: metrics: %w", err)
	}
	isp, err := meter.Int64Counter("concord_isp_delivery_results_total",
		metric.WithDescription("New delivery results by recipient ISP family (gmail, microsoft, yahoo, icloud, other), "+
			"egress pool class and outcome (delivered, deferred, bounced, expired). The ISP deferral ratio is "+
			"the deferred share of all outcomes."),
		metric.WithUnit("{result}"))
	if err != nil {
		return nil, fmt.Errorf("deliveryresult: metrics: %w", err)
	}
	return &Service{d: deps, results: results, bounces: bounces, isp: isp}, nil
}

// attributed is a result tied to its message by the VERP token.
type attributed struct {
	r   *Result
	tok verp.Token
}

// Record records a batch. Errors: model.ErrInvalid for more than MaxBatch
// results; store failures (model.ErrUnavailable and others), after which
// the whole batch may be retried.
func (s *Service) Record(ctx context.Context, results []Result) (Summary, error) {
	if len(results) > MaxBatch {
		return Summary{}, model.Invalid("results", fmt.Sprintf("at most %d results per batch", MaxBatch))
	}
	var sum Summary
	byOrg := map[model.OrgID][]attributed{}
	var orgs []model.OrgID
	for i := range results {
		result := &results[i]
		switch outcome := s.triage(result); outcome {
		case "ignored":
			sum.Ignored++
			s.count(ctx, result.Kind, outcome)
			continue
		case "rejected":
			sum.Rejected++
			s.count(ctx, result.Kind, outcome)
			continue
		}
		tok, err := s.d.Codec.Decode(result.ReturnPath)
		if err != nil {
			sum.Rejected++
			s.count(ctx, result.Kind, "rejected")
			s.d.Logger.WarnContext(ctx, "delivery result with an invalid VERP return path rejected", "kind", string(result.Kind))
			continue
		}
		if _, seen := byOrg[tok.OrgID]; !seen {
			orgs = append(orgs, tok.OrgID)
		}
		byOrg[tok.OrgID] = append(byOrg[tok.OrgID], attributed{r: result, tok: tok})
	}
	var globals []model.Suppression
	var observed []reputation.Observation
	for _, org := range orgs {
		out, err := s.recordOrg(ctx, org, byOrg[org])
		if err != nil {
			s.observe(ctx, observed)
			return Summary{}, err
		}
		sum.Recorded += out.recorded
		sum.Rejected += out.rejected
		sum.Ignored += out.ignored
		globals = append(globals, out.globals...)
		observed = append(observed, out.observations()...)
	}
	s.observe(ctx, observed)
	for i := range globals {
		err := s.d.Suppressions.AddGlobalSuppression(ctx, globals[i])
		if err != nil && !errors.Is(err, model.ErrConflict) {
			return Summary{}, fmt.Errorf("deliveryresult: global suppression: %w", err)
		}
	}
	return sum, nil
}

// triage returns "ignored" or "rejected" for results that are not recorded
// before decoding, and "" otherwise.
func (s *Service) triage(result *Result) string {
	switch result.Kind {
	case KindDelivered, KindTransientFailure, KindBounce, KindExpiration:
	case KindFeedback:
		if !complaint(result.FeedbackType) {
			return "ignored"
		}
	default:
		return "ignored"
	}
	local := result.ReturnPath
	if at := strings.LastIndexByte(local, '@'); at >= 0 {
		local = local[:at]
	}
	if len(local) != verp.LocalPartLen {
		return "ignored" // not a VERP sender: not mail of the core
	}
	if result.EventKey == "" || len(result.EventKey) > MaxEventKey {
		return "rejected"
	}
	return ""
}

// complaint reports whether an ARF feedback type is a complaint (RFC 5965
// §7.3); not-spam and auth-failure reports are not.
func complaint(feedbackType string) bool {
	switch strings.ToLower(strings.TrimSpace(feedbackType)) {
	case "", "abuse", "fraud", "virus", "other":
		return true
	default:
		return false
	}
}

func (s *Service) count(ctx context.Context, k Kind, outcome string) {
	s.results.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", string(k)), attribute.String("outcome", outcome)))
}

type orgOutcome struct {
	recorded, rejected, ignored int
	globals                     []model.Suppression
	tallies                     []tally
	// org, pool and outcomes describe the new results for the
	// reputation windows (by sending domain and stream); poolClass is the
	// pool without the organization (the metric label).
	org       model.OrgID
	pool      map[model.Stream]string
	poolClass map[model.Stream]string
	outcomes  map[obsKey]model.OutcomeCounts
	order     []obsKey
}

type obsKey struct {
	domain model.DomainID
	stream model.Stream
}

// outcome counts one new result for the reputation windows.
func (o *orgOutcome) outcome(message *model.Message, k Kind, class *bounce.Classification) {
	var counts model.OutcomeCounts
	switch k {
	case KindDelivered:
		counts.Delivered = 1
	case KindTransientFailure:
		counts.Deferred = 1
	case KindFeedback:
		counts.Complained = 1
	case KindBounce, KindExpiration:
		counts.Bounced = 1
		if k == KindBounce && class != nil && class.Class == bounce.ClassHard {
			counts.HardBounced = 1
		}
	}
	key := obsKey{domain: message.DomainID, stream: message.Stream}
	if o.outcomes == nil {
		o.outcomes = map[obsKey]model.OutcomeCounts{}
	}
	if _, ok := o.outcomes[key]; !ok {
		o.order = append(o.order, key)
	}
	o.outcomes[key] = o.outcomes[key].Add(counts)
}

// observations returns the organization's new outcomes.
func (o *orgOutcome) observations() []reputation.Observation {
	out := make([]reputation.Observation, 0, len(o.order))
	for _, k := range o.order {
		out = append(out, reputation.Observation{
			OrgID: o.org, DomainID: k.domain, Stream: k.stream, Pool: o.pool[k.stream], Counts: o.outcomes[k],
		})
	}
	return out
}

// observe hands the committed outcomes to the observer; a failure is
// logged (the observer counts it) and never fails the batch.
func (s *Service) observe(ctx context.Context, obs []reputation.Observation) {
	if s.d.Observer == nil || len(obs) == 0 {
		return
	}
	if err := s.d.Observer.Observe(ctx, obs); err != nil {
		s.d.Logger.WarnContext(ctx, "counting delivery outcomes for reputation failed", "error", err)
	}
}

// tally is one metric observation, emitted after the transaction commits.
type tally struct {
	kind    Kind
	outcome string
	class   bounce.Class // set for recorded failures
	// isp and stream are set for new delivery outcomes (not complaints).
	isp    model.ISPFamily
	stream model.Stream
}

// recordOrg records one organization's results in one transaction.
func (s *Service) recordOrg(ctx context.Context, org model.OrgID, items []attributed) (orgOutcome, error) {
	var out orgOutcome
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		out = orgOutcome{org: org}
		w := &writer{s: s, org: org, tx: tx, msgs: map[model.MessageID]*message{}, out: &out}
		for _, it := range items {
			if err := w.add(ctx, it); err != nil {
				return err
			}
		}
		if err := w.flush(ctx); err != nil {
			return err
		}
		w.pools(ctx)
		return nil
	})
	if err != nil {
		return orgOutcome{}, fmt.Errorf("deliveryresult: recording: %w", err)
	}
	for _, tally := range out.tallies {
		s.count(ctx, tally.kind, tally.outcome)
		if tally.class != "" {
			s.bounces.Add(ctx, 1, metric.WithAttributes(
				attribute.String("class", string(tally.class)), attribute.String("kind", string(tally.kind))))
		}
		if tally.isp != "" {
			pool := out.poolClass[tally.stream]
			if pool == "" {
				pool = "unknown"
			}
			s.isp.Add(ctx, 1, metric.WithAttributes(attribute.String("isp", string(tally.isp)),
				attribute.String("pool", pool), attribute.String("outcome", ispOutcome(tally.kind))))
		}
	}
	return out, nil
}

// ispOutcome names a delivery result kind in concord_isp_delivery_results_total.
func ispOutcome(k Kind) string {
	switch k {
	case KindTransientFailure:
		return "deferred"
	case KindBounce:
		return "bounced"
	case KindExpiration:
		return "expired"
	default:
		return "delivered"
	}
}

// message is a loaded message and the IDs of its recorded events.
type message struct {
	m     model.Message
	known map[model.EventID]bool
}

type writer struct {
	s      *Service
	org    model.OrgID
	tx     ports.Stores
	msgs   map[model.MessageID]*message
	events []model.Event
	sups   []model.Suppression
	out    *orgOutcome
}

// errNoMessage reports a token naming a message that does not exist in the
// organization.
var errNoMessage = errors.New("deliveryresult: no such message")

func (w *writer) load(ctx context.Context, id model.MessageID) (*message, error) {
	if m, ok := w.msgs[id]; ok {
		if m == nil {
			return nil, errNoMessage
		}
		return m, nil
	}
	stored, err := w.tx.Messages.GetMessage(ctx, w.org, id)
	if errors.Is(err, model.ErrNotFound) {
		w.msgs[id] = nil
		return nil, errNoMessage
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by recordOrg
	}
	known := map[model.EventID]bool{}
	page := model.PageRequest{Size: model.MaxPageSize}
	for range maxKnownPages {
		p, err := w.tx.Messages.ListMessageEvents(ctx, w.org, id, page)
		if err != nil {
			return nil, err //nolint:wrapcheck // wrapped by recordOrg
		}
		for i := range p.Items {
			known[p.Items[i].ID] = true
		}
		if p.NextCursor == "" {
			break
		}
		page.Cursor = p.NextCursor
	}
	w.msgs[id] = &message{m: stored, known: known}
	return w.msgs[id], nil
}

func (w *writer) reject(k Kind) {
	w.out.rejected++
	w.out.tallies = append(w.out.tallies, tally{kind: k, outcome: "rejected"})
}

func (w *writer) add(ctx context.Context, attributedResult attributed) error {
	result := attributedResult.r
	msg, err := w.load(ctx, attributedResult.tok.MessageID)
	if errors.Is(err, errNoMessage) {
		w.reject(result.Kind)
		return nil
	}
	if err != nil {
		return err
	}
	if attributedResult.tok.Recipient >= len(msg.m.Recipients) {
		w.reject(result.Kind)
		return nil
	}
	rcpt := msg.m.Recipients[attributedResult.tok.Recipient].Email
	if result.Recipient != "" && !strings.EqualFold(strings.TrimSpace(result.Recipient), rcpt) {
		w.reject(result.Kind)
		return nil
	}
	id := derivedID(w.org, result.EventKey, "event")
	evID := model.NewEventID(id)
	occurredAt := result.OccurredAt.UTC()
	if result.OccurredAt.IsZero() {
		occurredAt = w.s.d.Clock.Now()
	}
	event, class := w.event(result, &msg.m, rcpt, occurredAt)
	event.ID = evID
	w.out.recorded++
	if msg.known[evID] {
		w.out.tallies = append(w.out.tallies, tally{kind: result.Kind, outcome: "duplicate"})
		// The tenant suppression committed with the event, but the
		// platform-wide one is written after the commit and may be missing
		// (a failed write or a crash in between): queue it again. Its
		// derived ID makes the retry idempotent.
		w.globalOnly(result, rcpt, class, occurredAt)
		return nil
	}
	msg.known[evID] = true
	w.events = append(w.events, event)
	w.out.outcome(&msg.m, result.Kind, class)
	t := tally{kind: result.Kind, outcome: "recorded"}
	if class != nil {
		t.class = class.Class
	}
	if result.Kind != KindFeedback {
		t.isp, t.stream = model.ISPFamilyOf(rcpt), msg.m.Stream
	}
	w.out.tallies = append(w.out.tallies, t)
	w.suppress(result, &msg.m, rcpt, class, occurredAt)
	return nil
}

// event maps a result to a message event; class is set for failures.
func (w *writer) event(result *Result, m *model.Message, rcpt string, at time.Time) (model.Event, *bounce.Classification) {
	event := model.Event{OrgID: w.org, MessageID: m.ID, Recipient: rcpt, SMTPCode: result.SMTPCode, OccurredAt: at}
	switch result.Kind {
	case KindDelivered:
		event.Type = model.EventDelivered
		event.Detail = detail("delivered", result.Enhanced, result.Diagnostic)
		return event, nil
	case KindFeedback:
		event.Type, event.SMTPCode = model.EventComplained, 0
		event.Detail = detail("complaint", strings.ToLower(strings.TrimSpace(result.FeedbackType)))
		return event, nil
	case KindTransientFailure:
		// The timeline shows the deferral, but the recipient stays "sent"
		// (model.RecipientStatus.Replaces): the MTA owns its retries, and
		// the outbox must not inject the recipient again.
		event.Type = model.EventDeferred
		return failure(event, result, "")
	case KindExpiration:
		event.Type = model.EventBounced
		return failure(event, result, "expired")
	default: // KindBounce (triage admits no other kind)
		event.Type = model.EventBounced
		return failure(event, result, "")
	}
}

// failure classifies a failed delivery. Only a bounce can suppress: a
// transient failure is retried and an expiration only shows the MTA gave
// up, neither proves the address is gone.
func failure(ev model.Event, r *Result, prefix string) (model.Event, *bounce.Classification) {
	c := bounce.Classify(r.SMTPCode, r.Enhanced, r.Diagnostic)
	if r.Kind != KindBounce {
		c.Scope = bounce.ScopeNone
	}
	ev.Detail = detail(prefix, string(c.Class), c.Enhanced, r.Diagnostic)
	return ev, &c
}

func detail(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return transport.SanitizeDetail(strings.Join(nonEmpty, " "))
}

// suppress queues the suppressions a result calls for (docs/DELIVERABILITY.md
// §4.4): a hard bounce suppresses the recipient for the tenant on every
// stream, and platform-wide for an invalid address; a complaint suppresses
// the recipient for the tenant on the message's stream.
func (w *writer) suppress(result *Result, m *model.Message, rcpt string, class *bounce.Classification, at time.Time) {
	base := model.Suppression{OrgID: w.org, Email: rcpt, CreatedAt: at}
	switch {
	case result.Kind == KindFeedback:
		base.Reason, base.Stream = model.SuppressComplaint, m.Stream
		base.Detail = detail("feedback loop complaint", strings.ToLower(strings.TrimSpace(result.FeedbackType)))
	case class != nil && class.Scope != bounce.ScopeNone:
		base.Reason, base.Stream = model.SuppressHardBounce, model.StreamAll
		base.Detail = detail("hard bounce", class.Enhanced)
		w.globalOnly(result, rcpt, class, at)
	default:
		return
	}
	base.ID = model.NewSuppressionID(derivedID(w.org, result.EventKey, "suppression"))
	w.sups = append(w.sups, base)
}

// globalOnly queues the platform-wide suppression of an invalid address
// (an RFC 3463 X.1.x hard bounce); other results call for none.
func (w *writer) globalOnly(r *Result, rcpt string, class *bounce.Classification, at time.Time) {
	if r.Kind == KindFeedback || class == nil || class.Scope != bounce.ScopeGlobal {
		return
	}
	w.out.globals = append(w.out.globals, model.Suppression{
		ID:    model.NewSuppressionID(derivedID(w.org, r.EventKey, "global")),
		Email: rcpt, Reason: model.SuppressHardBounce, Stream: model.StreamAll,
		Detail: detail("hard bounce", class.Enhanced), CreatedAt: at,
	})
}

// pools resolves the egress pool of each stream from the organization's
// trust tier (the pool its mail is routed to now) for the pool counters
// that judge the warmup, and the pool class (probation, tx, mkt or
// dedicated, never the organization) for the ISP metric. Without the
// organization the pool counters are skipped and the class is "unknown".
func (w *writer) pools(ctx context.Context) {
	if len(w.out.order) == 0 {
		return
	}
	o, err := w.tx.Organizations.GetOrganization(ctx, w.org)
	if err != nil {
		return
	}
	w.out.pool, w.out.poolClass = map[model.Stream]string{}, map[model.Stream]string{}
	for _, k := range w.out.order {
		w.out.pool[k.stream] = model.InventoryPool(w.org, o.TrustTier, k.stream)
		w.out.poolClass[k.stream] = model.PoolFor(o.TrustTier, k.stream)
	}
}

// flush appends the events, then adds the tenant suppressions; an existing
// entry for the address is kept.
func (w *writer) flush(ctx context.Context) error {
	if len(w.events) > 0 {
		if err := w.tx.Messages.AppendEvents(ctx, w.org, w.events); err != nil {
			return err //nolint:wrapcheck // wrapped by recordOrg
		}
	}
	for i := range w.sups {
		err := w.tx.Suppressions.AddSuppression(ctx, w.org, w.sups[i])
		if err != nil && !errors.Is(err, model.ErrConflict) {
			return err //nolint:wrapcheck // wrapped by recordOrg
		}
		if err := w.moveContact(ctx, &w.sups[i]); err != nil {
			return err
		}
	}
	return nil
}

// moveContact moves the contact of a suppressed address to the status the
// suppression implies (bounced, complained). A suppression of the
// transactional stream alone says nothing about marketing consent. An unknown
// address, or a move the status rules forbid, changes nothing.
func (w *writer) moveContact(ctx context.Context, suppression *model.Suppression) error {
	status, moves := model.ContactStatusForSuppression(suppression.Reason)
	if !moves || suppression.Stream == model.StreamTransactional || w.tx.Contacts == nil {
		return nil
	}
	if _, err := w.tx.Contacts.SetContactStatusByEmail(ctx, w.org, suppression.Email, status, suppression.CreatedAt); err != nil {
		return err //nolint:wrapcheck // wrapped by recordOrg
	}
	return nil
}

// derivedID returns a stable UUID (version 8, RFC 9562) for a result, so
// redelivered results map to the same IDs.
func derivedID(org model.OrgID, key, purpose string) model.UUID {
	h := sha256.New()
	for _, part := range []string{"concord-delivery-result", purpose, string(org), key} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	var u model.UUID
	copy(u[:], h.Sum(nil))
	u[6] = (u[6] & 0x0f) | 0x80 // version 8
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 9562 variant
	return u
}
