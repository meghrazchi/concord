package policy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// BindingGate enforces the credential's bindings: AllowedFrom (the only
// sender address, header and envelope) and DomainID (the only domain). It is
// the credential gate of docs/DELIVERABILITY.md §2, so a binding violation is
// UNAUTHORIZED_SCOPE on every path, like model.ErrPermissionDenied.
//
// A mailbox principal (an app password, SMTP submission by a mail client)
// may only send as its mailbox or as an alias of the same organization that
// delivers to the mailbox, in the header and the envelope.
type BindingGate struct {
	// Domains loads the bound domain and the domain of a sender alias.
	Domains DomainReader
	// Aliases resolves sender aliases; nil allows the mailbox address only.
	Aliases AliasReader
}

// mailboxMayUse reports whether a mailbox principal may send as addr.
func (g BindingGate) mailboxMayUse(ctx context.Context, principal model.Principal, addr string) (bool, error) {
	if strings.EqualFold(addr, principal.MailboxAddress) {
		return true, nil
	}
	if g.Aliases == nil {
		return false, nil
	}
	local, domainName, ok := model.SplitAddress(strings.ToLower(addr))
	if !ok || local == model.CatchAllLocalPart { // the catch-all is never a sending identity
		return false, nil
	}
	domain, err := g.Domains.GetDomainByName(ctx, principal.OrgID, domainName)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, unavailable("sender domain", err)
	}
	alias, err := g.Aliases.GetAliasByLocalPart(ctx, principal.OrgID, domain.ID, local)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, unavailable("sender alias", err)
	}
	for _, target := range alias.Targets {
		if strings.EqualFold(target, principal.MailboxAddress) {
			return true, nil
		}
	}
	return false, nil
}

// checkMailboxSender requires a mailbox principal's From and envelope sender
// to be the mailbox or an alias that delivers to it.
func (g BindingGate) checkMailboxSender(ctx context.Context, evaluation *Evaluation) error {
	principal := evaluation.Input.Principal
	if principal.MailboxAddress == "" {
		return nil
	}
	for _, addr := range []string{evaluation.Input.From, evaluation.Input.EnvelopeFrom} {
		if addr == "" {
			continue
		}
		allowed, err := g.mailboxMayUse(ctx, principal, addr)
		if err != nil {
			return err
		}
		if !allowed {
			return reject(reason.UnauthorizedScope, "a mailbox may only send from its own address or an alias that delivers to it")
		}
	}
	return nil
}

// Name implements Gate.
func (BindingGate) Name() string { return "binding" }

// Check implements Gate.
func (g BindingGate) Check(ctx context.Context, evaluation *Evaluation) error {
	principal := evaluation.Input.Principal
	if principal.AllowedFrom != "" {
		allowed, err := model.NormalizeEmail(principal.AllowedFrom)
		if err != nil || !strings.EqualFold(allowed, evaluation.Input.From) ||
			(evaluation.Input.EnvelopeFrom != "" && !strings.EqualFold(allowed, evaluation.Input.EnvelopeFrom)) {
			return reject(reason.UnauthorizedScope, "this key may only send from its allowed sender address")
		}
	}
	if err := g.checkMailboxSender(ctx, evaluation); err != nil {
		return err
	}
	if principal.DomainID == "" {
		return nil
	}
	domain, err := g.Domains.GetDomain(ctx, principal.OrgID, principal.DomainID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return reject(reason.UnauthorizedScope, "the domain this key is bound to no longer exists")
	case err != nil:
		return unavailable("bound domain", err)
	}
	if !aligned(evaluation.Input.From, domain.Name) || (evaluation.Input.EnvelopeFrom != "" && !aligned(evaluation.Input.EnvelopeFrom, domain.Name)) {
		return reject(reason.UnauthorizedScope, "this key may only send from "+domain.Name)
	}
	return nil
}

// DomainGate resolves the sending domain from the From address (the domain
// itself or its closest registered parent) and requires that it may send.
type DomainGate struct {
	// Domains looks domains up by name.
	Domains DomainReader
}

// Name implements Gate.
func (DomainGate) Name() string { return "domain" }

// Check implements Gate.
func (g DomainGate) Check(ctx context.Context, evaluation *Evaluation) error {
	name := model.EmailDomain(evaluation.Input.From)
	for candidate := name; strings.Contains(candidate, "."); {
		domain, err := g.Domains.GetDomainByName(ctx, evaluation.Input.Principal.OrgID, candidate)
		switch {
		case err == nil:
			if !domain.Status.CanSend() {
				return reject(reason.DomainNotVerified, "domain "+domain.Name+" is "+string(domain.Status)+
					"; publish its DNS records and verify it before sending")
			}
			if domain.Status == model.DomainDegradedDNS {
				if err := g.degraded(ctx, evaluation, domain); err != nil {
					return err
				}
			}
			evaluation.Domain = domain
			return nil
		case !errors.Is(err, model.ErrNotFound):
			return unavailable("domain lookup", err)
		}
		_, candidate, _ = strings.Cut(candidate, ".")
	}
	return reject(reason.DomainNotAligned, "sender domain "+name+" is not a domain of this organization")
}

// blockingPurposes are the records without which mail from a domain fails
// authentication: DKIM (no aligned signature) and the return-path (no
// aligned SPF, and bounces are lost). A degraded_dns domain whose stored
// checks found one of them missing or wrong may not send; a domain degraded
// by any other record (SPF include, DMARC, ownership) sends with a warning
// (docs/DELIVERABILITY.md §2, gate 2).
var blockingPurposes = []model.DNSRecordPurpose{model.DNSDKIM, model.DNSReturnPath}

// definitiveFailure reports whether a check found the record absent or
// wrong. A temporary lookup error (or a check that never ran) says nothing
// about the record: like the reconciler, which never degrades a domain on
// one, the gate does not refuse on it.
func definitiveFailure(status model.DNSCheckStatus) bool {
	return status == model.DNSCheckMissing || status == model.DNSCheckMismatch
}

// degraded applies gate 2 to a degraded_dns domain from its last stored
// checks. A blocking record found missing or wrong refuses the message;
// one whose lookup failed temporarily does not (the record was verified
// when the domain last became active, and a resolver hiccup on our side
// must not turn into a permanent 550). It fails closed when no check of a
// blocking purpose was ever stored.
func (g DomainGate) degraded(ctx context.Context, evaluation *Evaluation, domain model.Domain) error {
	checks, err := g.Domains.ListDNSChecks(ctx, evaluation.Input.Principal.OrgID, domain.ID)
	if err != nil {
		return unavailable("domain checks", err)
	}
	for _, purpose := range blockingPurposes {
		found := false
		for i := range checks {
			check := &checks[i]
			if check.Record.Purpose != purpose || !check.Record.Required {
				continue
			}
			found = true
			if definitiveFailure(check.Status) {
				return reject(reason.DomainNotVerified, "domain "+domain.Name+" fails its "+string(purpose)+
					" DNS check ("+string(check.Status)+" at "+check.Record.Name+"); fix the record and verify the domain before sending")
			}
		}
		if !found {
			return reject(reason.DomainNotVerified, "domain "+domain.Name+" has no verified "+string(purpose)+
				" DNS record; verify the domain before sending")
		}
	}
	evaluation.Warn(WarnDomainDNSDegraded)
	return nil
}

// AlignmentGate requires the header and envelope senders to be on the
// sending domain or a subdomain of it (DKIM d= and SPF alignment).
type AlignmentGate struct{}

// Name implements Gate.
func (AlignmentGate) Name() string { return "alignment" }

// Check implements Gate.
func (AlignmentGate) Check(_ context.Context, evaluation *Evaluation) error {
	if !aligned(evaluation.Input.From, evaluation.Domain.Name) {
		return reject(reason.DomainNotAligned, "the From address is not aligned with the sending domain")
	}
	if evaluation.Input.EnvelopeFrom != "" && !aligned(evaluation.Input.EnvelopeFrom, evaluation.Domain.Name) {
		return reject(reason.DomainNotAligned, "the envelope sender is not aligned with the From domain "+evaluation.Domain.Name)
	}
	return nil
}

// ScopeGate requires the scope of the message's stream.
type ScopeGate struct{}

// Name implements Gate.
func (ScopeGate) Name() string { return "scope" }

// Check implements Gate.
func (ScopeGate) Check(_ context.Context, evaluation *Evaluation) error {
	if s := model.StreamScope(evaluation.Input.Stream); !evaluation.Input.Principal.HasScope(s) {
		return reject(reason.UnauthorizedScope, "sending on the "+string(evaluation.Input.Stream)+" stream requires the "+string(s)+" scope")
	}
	return nil
}

// OneClickValue is the required List-Unsubscribe-Post value (RFC 8058).
const OneClickValue = "List-Unsubscribe=One-Click"

// ComplianceGate guarantees one-click unsubscribe on marketing mail
// (gate 10). A message that carries its own List-Unsubscribe must carry
// "List-Unsubscribe-Post: List-Unsubscribe=One-Click" with it. A message
// that carries neither header is accepted only when PlatformUnsubscribe is
// set: the delivery path then adds the platform's headers (internal/core/
// unsubscribe), and refuses to send the message if it cannot. Without it,
// such a message is refused as before.
type ComplianceGate struct {
	// PlatformUnsubscribe reports that the core adds its own one-click
	// headers to marketing mail without them (CONCORD_UNSUBSCRIBE_SECRETS
	// and CONCORD_UNSUBSCRIBE_BASE_URL are set).
	PlatformUnsubscribe bool
}

// Name implements Gate.
func (ComplianceGate) Name() string { return "compliance" }

// Check implements Gate.
func (g ComplianceGate) Check(_ context.Context, evaluation *Evaluation) error {
	if evaluation.Input.Stream != model.StreamMarketing {
		return nil
	}
	list := strings.TrimSpace(evaluation.Input.ListUnsubscribe)
	post := strings.TrimSpace(evaluation.Input.ListUnsubscribePost)
	switch {
	case list != "" && post == OneClickValue:
		return nil
	case list == "" && post == "" && g.PlatformUnsubscribe:
		return nil
	}
	return reject(reason.ComplianceMissing,
		"marketing mail requires List-Unsubscribe and \"List-Unsubscribe-Post: "+OneClickValue+"\" headers")
}

// SuppressionGate refuses suppressed recipients one by one.
type SuppressionGate struct {
	// Suppressions looks recipients up.
	Suppressions SuppressionFinder
}

// Name implements Gate.
func (SuppressionGate) Name() string { return "suppression" }

// Check implements Gate.
func (g SuppressionGate) Check(ctx context.Context, evaluation *Evaluation) error {
	found, err := g.Suppressions.FindSuppressions(ctx, evaluation.Input.Principal.OrgID, evaluation.Accepted(), evaluation.Input.Stream)
	if err != nil {
		return unavailable("suppression lookup", err)
	}
	for email := range found {
		evaluation.Refuse(email, reason.Suppressed)
	}
	return nil
}

// consume takes n units of key; a refusal carries retry_after metadata.
//
// Units are not returned when a later gate refuses the send or the limiter
// fails, and a limiter call that times out may still have consumed on the
// server. Both over-count, which fails closed; checking every limit in one
// call that consumes only if all allow is the follow-up of ADR-031.
func consume(ctx context.Context, limiter ports.RateLimiter, key string, limit ports.RateLimit, n int, refusal reason.Reason, what string) error {
	if limit.Limit <= 0 || n > limit.Limit {
		return reject(refusal, "this message has more recipients than the "+what+" allows ("+strconv.Itoa(max(limit.Limit, 0))+")")
	}
	decision, err := limiter.Allow(ctx, key, limit, n)
	if err != nil {
		return unavailable("rate limiter", err)
	}
	if decision.Allowed {
		return nil
	}
	return &model.RejectionError{
		Reason:   refusal,
		Message:  "the " + what + " is exhausted; retry after " + retryAfter(decision.RetryAfter) + " seconds",
		Metadata: map[string]string{"retry_after": retryAfter(decision.RetryAfter)},
	}
}

// HourlyRateGate enforces the organization's hourly rate (recipients across
// all streams).
type HourlyRateGate struct {
	// Limiter counts units.
	Limiter ports.RateLimiter
	// HourlyLimit is the recipients per hour.
	HourlyLimit int
}

// Name implements Gate.
func (HourlyRateGate) Name() string { return "hourly_rate" }

// Check implements Gate.
func (g HourlyRateGate) Check(ctx context.Context, evaluation *Evaluation) error {
	return consume(ctx, g.Limiter, "org:"+string(evaluation.Organization.ID)+":send:hour",
		ports.RateLimit{Limit: g.HourlyLimit, Window: time.Hour}, len(evaluation.Accepted()), reason.RateLimited, "hourly send rate")
}

// LimitResolver reads the effective value of a catalog limit for an
// organization (implemented by *settings.Service). The gates read nothing
// else from the catalog: it holds thresholds, never switches (ADR-032
// point 3).
type LimitResolver interface {
	// Effective resolves key for org. The organization row is the one the
	// engine already loaded, so a call costs one cached lookup.
	Effective(ctx context.Context, org model.Organization, key string) (settings.Effective, error)
}

// effectiveLimit reads an int limit through resolver.
func effectiveLimit(ctx context.Context, resolver LimitResolver, org model.Organization, key string) (settings.Effective, int, error) {
	effective, err := resolver.Effective(ctx, org, key)
	if err != nil {
		return settings.Effective{}, 0, unavailable("settings", err)
	}
	value, ok := effective.Value.(int64)
	if !ok {
		return settings.Effective{}, 0, unavailable("settings", fmt.Errorf("%s is not an integer limit", key))
	}
	// The catalog's ranges keep limits far below this; a value outside it
	// means a broken catalog, so the send fails closed instead of wrapping.
	if value < 0 || value > math.MaxInt32 {
		return settings.Effective{}, 0, unavailable("settings", fmt.Errorf("%s is outside the limits a gate accepts", key))
	}
	return effective, int(value), nil
}

// DailyQuotaGate enforces the organization's daily quota: the effective
// value of the catalog setting sending.daily_quota (the plan's daily sends,
// the organization's own lower choice, or a staff override), recipients
// across all streams. An organization without a plan keeps its own
// DailySendQuota as the plan layer (ADR-027 addendum). The limit is read
// from the organization row the engine already loaded and the catalog's
// per-replica cache, so the check stays one limiter round trip.
type DailyQuotaGate struct {
	// Limiter counts units.
	Limiter ports.RateLimiter
	// Settings resolves the limit; nil means every organization uses its
	// own DailySendQuota.
	Settings LimitResolver
}

// Name implements Gate.
func (DailyQuotaGate) Name() string { return "daily_quota" }

// Check implements Gate.
func (g DailyQuotaGate) Check(ctx context.Context, evaluation *Evaluation) error {
	org := evaluation.Organization
	limit, planName, source := org.DailySendQuota, org.Plan, settings.Source("")
	if g.Settings != nil {
		effective, resolved, err := effectiveLimit(ctx, g.Settings, org, settings.KeyDailyQuota)
		if err != nil {
			return err
		}
		limit, planName, source = resolved, effective.PlanName, effective.Source
	}
	err := consume(ctx, g.Limiter, "org:"+string(org.ID)+":send:day",
		ports.RateLimit{Limit: limit, Window: 24 * time.Hour}, len(evaluation.Accepted()),
		reason.QuotaExceeded, "daily send quota")
	var rejection *model.RejectionError
	if errors.As(err, &rejection) && (planName != "" || source == settings.SourceOverride) {
		if rejection.Metadata == nil {
			rejection.Metadata = map[string]string{}
		}
		if planName != "" {
			rejection.Metadata["plan"] = planName
		}
		if source != "" {
			rejection.Metadata["source"] = string(source)
		}
		rejection.Metadata["limit"] = strconv.Itoa(limit)
	}
	return err
}

// MCPBudgetGate limits the recipients an MCP credential may send to per
// hour, so an agent cannot be turned into a spam cannon.
type MCPBudgetGate struct {
	// Limiter counts units.
	Limiter ports.RateLimiter
	// Budget is the recipients per credential per hour when Settings is nil.
	Budget int
	// Settings resolves the effective value of sending.mcp_hourly_budget
	// (an organization without a plan gets the environment's budget as its
	// plan layer); nil means Budget for everyone.
	Settings LimitResolver
}

// Name implements Gate.
func (MCPBudgetGate) Name() string { return "mcp_budget" }

// Check implements Gate.
func (g MCPBudgetGate) Check(ctx context.Context, evaluation *Evaluation) error {
	principal := evaluation.Input.Principal
	if principal.Kind != model.CredentialMCP {
		return nil
	}
	budget := g.Budget
	if g.Settings != nil {
		_, resolved, err := effectiveLimit(ctx, g.Settings, evaluation.Organization, settings.KeyMCPHourlyBudget)
		if err != nil {
			return err
		}
		budget = resolved
	}
	return consume(ctx, g.Limiter, "org:"+string(principal.OrgID)+":cred:"+principal.ActorID()+":mcp:hour",
		ports.RateLimit{Limit: budget, Window: time.Hour}, len(evaluation.Accepted()), reason.QuotaExceeded, "MCP send budget")
}

// TrustTierGate refuses organizations whose trust tier is suspended. It
// spends nothing.
type TrustTierGate struct{}

// Name implements Gate.
func (TrustTierGate) Name() string { return "trust_tier" }

// Check implements Gate.
func (TrustTierGate) Check(_ context.Context, evaluation *Evaluation) error {
	if evaluation.Organization.TrustTier == model.TrustSuspended {
		return reject(reason.SendingPaused, "sending is suspended for this organization; contact support")
	}
	return nil
}

// ProbationGate applies the small daily cap of organizations in the
// probation trust tier.
type ProbationGate struct {
	// Limiter counts units.
	Limiter ports.RateLimiter
	// DailyCap is the recipients per day in probation.
	DailyCap int
}

// Name implements Gate.
func (ProbationGate) Name() string { return "probation" }

// Check implements Gate.
func (g ProbationGate) Check(ctx context.Context, evaluation *Evaluation) error {
	if evaluation.Organization.TrustTier != model.TrustProbation {
		return nil
	}
	return consume(ctx, g.Limiter, "org:"+string(evaluation.Organization.ID)+":probation:day",
		ports.RateLimit{Limit: g.DailyCap, Window: 24 * time.Hour}, len(evaluation.Accepted()),
		reason.QuotaExceeded, "probation daily cap")
}

// ScanGate scans the message for malware.
type ScanGate struct {
	// Scanner returns the verdict.
	Scanner ports.Scanner
}

// Name implements Gate.
func (ScanGate) Name() string { return "scan" }

// Check implements Gate.
func (g ScanGate) Check(ctx context.Context, evaluation *Evaluation) error {
	res, err := g.Scanner.Scan(ctx, bytes.NewReader(evaluation.Input.Content))
	if err != nil {
		return unavailable("scanner", err)
	}
	if !res.Clean {
		return reject(reason.MalwareDetected, "malware detected ("+res.Signature+"); remove the infected content")
	}
	return nil
}
