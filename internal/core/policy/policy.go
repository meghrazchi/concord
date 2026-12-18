// Package policy is the pre-send gate pipeline of the Mail Core (ADR-023,
// docs/DELIVERABILITY.md §2). Every outbound message, whatever its entry
// point, is evaluated by Engine.Evaluate before it is stored or queued; there
// is no bypass.
//
// Gates are named types evaluated in a fixed order. A gate either refuses the
// whole message with a *model.RejectionError carrying a stable reason code,
// or refuses individual recipients (suppression), in which case evaluation
// continues with the remaining recipients. When no recipient is left the
// remaining gates are skipped and no quota is consumed.
//
// The limiter cannot give units back, so every gate that spends nothing
// (trust tier, circuit breaker, content lint, scan, spam score) runs before
// the first limiter call. Among them the local, CPU-only content lint
// (bounded to a few milliseconds) runs before the two network checks, so
// a refused message never reaches ClamAV or Rspamd; the optional spam
// score, the slowest and probation-only by default, runs last. The
// limiters run from the narrowest to the widest: MCP credential
// budget, half-open breaker rate, probation cap, organization hourly rate,
// organization daily quota, then the organization's volume (anomaly
// detector) and the egress pool's warmup cap, which the whole platform
// shares and must not be spent by a message another gate refuses. A
// refusal by one of them leaves every wider counter untouched. Gates are
// deterministic given their dependencies and fail closed: a dependency error
// is an UNAVAILABLE rejection, never a pass (the one documented exception:
// an established organization's mail is sent on the content lint alone
// while the optional spam scorer is unavailable, SpamScoreGate).
package policy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Defaults for Config.
const (
	DefaultOrgHourlyLimit      = 10000
	DefaultMCPHourlyBudget     = 100
	DefaultProbationDailyCap   = 100
	DefaultHalfOpenHourlyLimit = 100
)

// Config holds the limits the gates enforce.
type Config struct {
	// OrgHourlyLimit is the number of recipients an organization may send
	// to per hour (all streams).
	OrgHourlyLimit int
	// MCPHourlyBudget is the number of recipients one MCP credential may
	// send to per hour (CONCORD_MCP_HOURLY_BUDGET).
	MCPHourlyBudget int
	// ProbationDailyCap is the number of recipients an organization in the
	// probation trust tier may send to per day, on top of its daily quota.
	ProbationDailyCap int
	// PlatformUnsubscribe lets marketing mail without List-Unsubscribe
	// headers pass the compliance gate, because the delivery path adds the
	// platform's one-click headers (ComplianceGate).
	PlatformUnsubscribe bool
	// HalfOpenHourlyLimit is the number of recipients per hour a subject
	// whose circuit breaker is half-open may send to.
	HalfOpenHourlyLimit int
	// Content configures the content lint and spam score gates.
	Content ContentConfig
}

func (c Config) withDefaults() Config {
	if c.OrgHourlyLimit <= 0 {
		c.OrgHourlyLimit = DefaultOrgHourlyLimit
	}
	if c.MCPHourlyBudget <= 0 {
		c.MCPHourlyBudget = DefaultMCPHourlyBudget
	}
	if c.ProbationDailyCap <= 0 {
		c.ProbationDailyCap = DefaultProbationDailyCap
	}
	if c.HalfOpenHourlyLimit <= 0 {
		c.HalfOpenHourlyLimit = DefaultHalfOpenHourlyLimit
	}
	return c
}

// OrganizationReader reads tenants (ports.OrganizationStore).
type OrganizationReader interface {
	// GetOrganization returns the organization.
	GetOrganization(ctx context.Context, id model.OrgID) (model.Organization, error)
}

// DomainReader reads sending domains (ports.DomainStore).
type DomainReader interface {
	// GetDomain returns one domain of orgID.
	GetDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error)
	// GetDomainByName returns orgID's domain with the normalized name.
	GetDomainByName(ctx context.Context, orgID model.OrgID, name string) (model.Domain, error)
	// ListDNSChecks returns the domain's last stored DNS check results
	// (read only for degraded_dns domains).
	ListDNSChecks(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DNSCheck, error)
}

// AliasReader looks up aliases (ports.InboxStore).
type AliasReader interface {
	// GetAliasByLocalPart returns the alias of a domain with a canonical
	// local part. Errors: model.ErrNotFound.
	GetAliasByLocalPart(ctx context.Context, orgID model.OrgID, domainID model.DomainID, localPart string) (model.Alias, error)
}

// SuppressionFinder looks up suppressions (ports.SuppressionStore).
type SuppressionFinder interface {
	// FindSuppressions returns the blocking entry of each suppressed address.
	FindSuppressions(ctx context.Context, orgID model.OrgID, emails []string, stream model.Stream) (map[string]model.Suppression, error)
}

// Deps are the gates' dependencies. All are required except ContentScorer
// and Meter.
type Deps struct {
	// Organizations reads the tenant (trust tier, daily quota).
	Organizations OrganizationReader
	// Domains resolves the sending domain.
	Domains DomainReader
	// Suppressions checks recipients.
	Suppressions SuppressionFinder
	// Aliases resolves the aliases a mailbox principal may send as
	// (ports.InboxStore); optional: without it such a principal may only
	// send as its own address.
	Aliases AliasReader
	// Limiter enforces rates and quotas.
	Limiter ports.RateLimiter
	// Scanner scans the message content.
	Scanner ports.Scanner
	// Reputation reads circuit breakers and counts the volume.
	Reputation ReputationReader
	// Warmup reports the egress warmup caps.
	Warmup WarmupCaps
	// ContentScorer is the optional external spam scorer (Rspamd); nil
	// runs the built-in content lint only.
	ContentScorer ports.ContentScorer
	// Settings resolves the per-tenant limits the quota and MCP budget
	// gates enforce through the settings catalog (ADR-032: default, plan,
	// organization, staff override); optional: nil enforces every
	// organization's own DailySendQuota and Config.MCPHourlyBudget.
	Settings LimitResolver
	// Meter records gate outcomes; optional (nil records nothing).
	Meter metric.Meter
}

// Input is one message to evaluate. Addresses must already be normalized
// (model.NormalizeEmail).
type Input struct {
	// Principal is the authenticated caller.
	Principal model.Principal
	// Stream is the concrete stream of the message.
	Stream model.Stream
	// From is the header From address.
	From string
	// EnvelopeFrom is the SMTP MAIL FROM address; empty when it equals From.
	EnvelopeFrom string
	// Recipients are the unique recipient addresses in request order.
	Recipients []string
	// ListUnsubscribe is the List-Unsubscribe header value.
	ListUnsubscribe string
	// ListUnsubscribePost is the List-Unsubscribe-Post header value.
	ListUnsubscribePost string
	// Content is the complete message, scanned for malware.
	Content []byte
}

// RecipientDecision is the verdict for one recipient.
type RecipientDecision struct {
	// Email is the recipient address.
	Email string
	// Reason is empty when the recipient is accepted, otherwise the reason
	// it was refused (for example reason.Suppressed).
	Reason reason.Reason
}

// Accepted reports whether the recipient passed every gate.
func (d RecipientDecision) Accepted() bool { return d.Reason == "" }

// Warning is a condition that did not block the message but hurts its
// deliverability (for example a degraded DMARC record).
type Warning string

// Warnings.
const (
	// WarnDomainDNSDegraded: the sending domain is degraded_dns, but its
	// last check found no DKIM or return-path record missing or wrong.
	WarnDomainDNSDegraded Warning = "domain_dns_degraded"
)

// Decision is the outcome of a message that was not refused as a whole.
type Decision struct {
	// Organization is the sending tenant.
	Organization model.Organization
	// Domain is the resolved sending domain.
	Domain model.Domain
	// Recipients holds one verdict per input recipient, in input order.
	Recipients []RecipientDecision
	// Warnings lists non-blocking conditions, each once.
	Warnings []Warning
	// ContentRules are the codes of the content lint rules the message
	// breaks (below the reject threshold), highest weight first.
	ContentRules []string
}

// AcceptedCount returns the number of accepted recipients.
func (d Decision) AcceptedCount() int {
	n := 0
	for _, r := range d.Recipients {
		if r.Accepted() {
			n++
		}
	}
	return n
}

// Evaluation is the state a gate inspects and updates.
type Evaluation struct {
	// Input is the message under evaluation.
	Input Input
	// Organization is the sending tenant (loaded before the first gate).
	Organization model.Organization
	// Domain is the sending domain (set by DomainGate).
	Domain model.Domain
	// Now is the evaluation time.
	Now time.Time
	// Warnings are the non-blocking conditions found so far.
	Warnings []Warning
	// refused maps refused recipients to their reason.
	refused map[string]reason.Reason
	// throttled are the subjects whose breaker is half-open (set by
	// BreakerGate for BreakerProbeGate).
	throttled []model.ReputationSubject
	// contentRules are the broken content rules (set by ContentLintGate).
	contentRules []string
}

// Warn records a non-blocking condition once.
func (e *Evaluation) Warn(w Warning) {
	if !slices.Contains(e.Warnings, w) {
		e.Warnings = append(e.Warnings, w)
	}
}

// Refuse refuses one recipient; the message continues for the others.
func (e *Evaluation) Refuse(email string, r reason.Reason) {
	if _, done := e.refused[email]; !done {
		e.refused[email] = r
	}
}

// Accepted returns the recipients not refused so far, in input order.
func (e *Evaluation) Accepted() []string {
	out := make([]string, 0, len(e.Input.Recipients))
	for _, r := range e.Input.Recipients {
		if _, no := e.refused[r]; !no {
			out = append(out, r)
		}
	}
	return out
}

// Gate is one named policy check.
type Gate interface {
	// Name identifies the gate in logs and metrics.
	Name() string
	// Check returns a *model.RejectionError (possibly wrapped) to refuse the
	// message, refuses single recipients through e.Refuse, or returns nil.
	Check(ctx context.Context, e *Evaluation) error
}

// Engine evaluates the gate pipeline.
type Engine struct {
	orgs      OrganizationReader
	clock     ports.Clock
	gates     []Gate
	content   *content
	rejected  metric.Int64Counter
	recipient metric.Int64Counter
	warnings  metric.Int64Counter
}

// New returns an engine with the standard gates in their documented order.
func New(deps Deps, cfg Config, clk ports.Clock) (*Engine, error) {
	if deps.Organizations == nil || deps.Domains == nil || deps.Suppressions == nil ||
		deps.Limiter == nil || deps.Scanner == nil || deps.Reputation == nil || deps.Warmup == nil || clk == nil {
		return nil, errors.New("policy: every dependency is required")
	}
	cfg = cfg.withDefaults()
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("policy")
	}
	rejected, err := meter.Int64Counter("concord_policy_rejections_total",
		metric.WithDescription("Messages refused by a policy gate, by gate and reason."))
	if err != nil {
		return nil, fmt.Errorf("policy: metrics: %w", err)
	}
	recipient, err := meter.Int64Counter("concord_policy_recipient_refusals_total",
		metric.WithDescription("Single recipients refused by a policy gate, by reason."))
	if err != nil {
		return nil, fmt.Errorf("policy: metrics: %w", err)
	}
	warnings, err := meter.Int64Counter("concord_policy_warnings_total",
		metric.WithDescription("Messages accepted with a non-blocking policy warning, by warning."))
	if err != nil {
		return nil, fmt.Errorf("policy: metrics: %w", err)
	}
	if err := cfg.Content.Validate(); err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	cont, err := newContent(meter, cfg.Content, deps.ContentScorer)
	if err != nil {
		return nil, err
	}
	return &Engine{orgs: deps.Organizations, clock: clk, rejected: rejected, recipient: recipient, warnings: warnings, content: cont, gates: []Gate{
		BindingGate{Domains: deps.Domains, Aliases: deps.Aliases},
		DomainGate{Domains: deps.Domains},
		AlignmentGate{},
		ScopeGate{},
		ComplianceGate{PlatformUnsubscribe: cfg.PlatformUnsubscribe},
		SuppressionGate{Suppressions: deps.Suppressions},
		TrustTierGate{},
		BreakerGate{Reputation: deps.Reputation},
		ContentLintGate{c: cont},
		ScanGate{Scanner: deps.Scanner},
		SpamScoreGate{c: cont},
		MCPBudgetGate{Limiter: deps.Limiter, Budget: cfg.MCPHourlyBudget, Settings: deps.Settings},
		BreakerProbeGate{Limiter: deps.Limiter, HourlyLimit: cfg.HalfOpenHourlyLimit},
		ProbationGate{Limiter: deps.Limiter, DailyCap: cfg.ProbationDailyCap},
		HourlyRateGate{Limiter: deps.Limiter, HourlyLimit: cfg.OrgHourlyLimit},
		DailyQuotaGate{Limiter: deps.Limiter, Settings: deps.Settings},
		AnomalyGate{Reputation: deps.Reputation},
		WarmupGate{Warmup: deps.Warmup, Limiter: deps.Limiter},
	}}, nil
}

// Gates returns the gate names in evaluation order.
func (en *Engine) Gates() []string {
	names := make([]string, len(en.gates))
	for i, g := range en.gates {
		names[i] = g.Name()
	}
	return names
}

// Evaluate runs every gate in order. It returns the first message-level
// refusal as an error matching *model.RejectionError (errors.As), a
// model.ErrInvalid for malformed input, or the decision. A decision may
// accept no recipient; the caller then reports the first refusal.
func (en *Engine) Evaluate(ctx context.Context, in Input) (Decision, error) {
	if in.Principal.OrgID == "" || !in.Stream.Valid() || in.From == "" || len(in.Recipients) == 0 {
		return Decision{}, model.Invalid("message", "principal, stream, sender and recipients are required")
	}
	org, err := en.orgs.GetOrganization(ctx, in.Principal.OrgID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return Decision{}, model.ErrUnauthenticated
	case err != nil:
		return Decision{}, unavailable("organization", err)
	}
	evaluation := &Evaluation{Input: in, Organization: org, Now: en.clock.Now(), refused: map[string]reason.Reason{}}
	for _, gate := range en.gates {
		if len(evaluation.Accepted()) == 0 {
			break
		}
		if err := gate.Check(ctx, evaluation); err != nil {
			refusal := reason.Unavailable
			if rej, ok := errors.AsType[*model.RejectionError](err); ok {
				refusal = rej.Reason
			}
			en.rejected.Add(ctx, 1, metric.WithAttributes(
				attribute.String("gate", gate.Name()), attribute.String("reason", string(refusal))))
			return Decision{}, fmt.Errorf("policy: %s gate: %w", gate.Name(), err)
		}
	}
	decision := Decision{
		Organization: org, Domain: evaluation.Domain, Recipients: make([]RecipientDecision, len(in.Recipients)),
		Warnings: evaluation.Warnings, ContentRules: evaluation.contentRules,
	}
	for _, warning := range evaluation.Warnings {
		en.warnings.Add(ctx, 1, metric.WithAttributes(attribute.String("warning", string(warning))))
	}
	for i, recipient := range in.Recipients {
		decision.Recipients[i] = RecipientDecision{Email: recipient, Reason: evaluation.refused[recipient]}
		if !decision.Recipients[i].Accepted() {
			en.recipient.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", string(evaluation.refused[recipient]))))
		}
	}
	return decision, nil
}

// reject builds a message-level refusal.
func reject(r reason.Reason, msg string) error { return &model.RejectionError{Reason: r, Message: msg} }

// unavailable is the fail-closed refusal for a dependency error; the cause
// stays in the chain for the caller's log.
func unavailable(what string, cause error) error {
	rej := &model.RejectionError{Reason: reason.Unavailable, Message: "a required service is temporarily unavailable; retry later"}
	return fmt.Errorf("policy: %s: %w: %w", what, rej, cause)
}

// aligned reports whether addr is on domain or one of its subdomains.
func aligned(addr, domain string) bool {
	d := strings.ToLower(model.EmailDomain(addr))
	domain = strings.ToLower(domain)
	return d != "" && domain != "" && (d == domain || strings.HasSuffix(d, "."+domain))
}

// retryAfter formats a wait as whole seconds (at least 1).
func retryAfter(d time.Duration) string {
	s := int64(math.Ceil(d.Seconds()))
	return strconv.FormatInt(max(s, 1), 10)
}
