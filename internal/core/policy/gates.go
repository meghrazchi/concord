package policy

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// BindingGate enforces the credential's bindings: AllowedFrom (the only
// sender address, header and envelope) and DomainID (the only domain). It is
// the credential gate of docs/DELIVERABILITY.md §2, so a binding violation is
// UNAUTHORIZED_SCOPE on every path, like model.ErrPermissionDenied.
type BindingGate struct {
	// Domains loads the bound domain.
	Domains DomainReader
}

// Name implements Gate.
func (BindingGate) Name() string { return "binding" }

// Check implements Gate.
func (g BindingGate) Check(ctx context.Context, e *Evaluation) error {
	p := e.Input.Principal
	if p.AllowedFrom != "" {
		allowed, err := model.NormalizeEmail(p.AllowedFrom)
		if err != nil || !strings.EqualFold(allowed, e.Input.From) ||
			(e.Input.EnvelopeFrom != "" && !strings.EqualFold(allowed, e.Input.EnvelopeFrom)) {
			return reject(reason.UnauthorizedScope, "this key may only send from its allowed sender address")
		}
	}
	if p.DomainID == "" {
		return nil
	}
	d, err := g.Domains.GetDomain(ctx, p.OrgID, p.DomainID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return reject(reason.UnauthorizedScope, "the domain this key is bound to no longer exists")
	case err != nil:
		return unavailable("bound domain", err)
	}
	if !aligned(e.Input.From, d.Name) || (e.Input.EnvelopeFrom != "" && !aligned(e.Input.EnvelopeFrom, d.Name)) {
		return reject(reason.UnauthorizedScope, "this key may only send from "+d.Name)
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
func (g DomainGate) Check(ctx context.Context, e *Evaluation) error {
	name := model.EmailDomain(e.Input.From)
	for candidate := name; strings.Contains(candidate, "."); {
		d, err := g.Domains.GetDomainByName(ctx, e.Input.Principal.OrgID, candidate)
		switch {
		case err == nil:
			if !d.Status.CanSend() {
				return reject(reason.DomainNotVerified, "domain "+d.Name+" is "+string(d.Status)+
					"; publish its DNS records and verify it before sending")
			}
			if d.Status == model.DomainDegradedDNS {
				if err := g.degraded(ctx, e, d); err != nil {
					return err
				}
			}
			e.Domain = d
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
func definitiveFailure(s model.DNSCheckStatus) bool {
	return s == model.DNSCheckMissing || s == model.DNSCheckMismatch
}

// degraded applies gate 2 to a degraded_dns domain from its last stored
// checks. A blocking record found missing or wrong refuses the message;
// one whose lookup failed temporarily does not (the record was verified
// when the domain last became active, and a resolver hiccup on our side
// must not turn into a permanent 550). It fails closed when no check of a
// blocking purpose was ever stored.
func (g DomainGate) degraded(ctx context.Context, e *Evaluation, d model.Domain) error {
	checks, err := g.Domains.ListDNSChecks(ctx, e.Input.Principal.OrgID, d.ID)
	if err != nil {
		return unavailable("domain checks", err)
	}
	for _, purpose := range blockingPurposes {
		found := false
		for i := range checks {
			c := &checks[i]
			if c.Record.Purpose != purpose || !c.Record.Required {
				continue
			}
			found = true
			if definitiveFailure(c.Status) {
				return reject(reason.DomainNotVerified, "domain "+d.Name+" fails its "+string(purpose)+
					" DNS check ("+string(c.Status)+" at "+c.Record.Name+"); fix the record and verify the domain before sending")
			}
		}
		if !found {
			return reject(reason.DomainNotVerified, "domain "+d.Name+" has no verified "+string(purpose)+
				" DNS record; verify the domain before sending")
		}
	}
	e.Warn(WarnDomainDNSDegraded)
	return nil
}

// AlignmentGate requires the header and envelope senders to be on the
// sending domain or a subdomain of it (DKIM d= and SPF alignment).
type AlignmentGate struct{}

// Name implements Gate.
func (AlignmentGate) Name() string { return "alignment" }

// Check implements Gate.
func (AlignmentGate) Check(_ context.Context, e *Evaluation) error {
	if !aligned(e.Input.From, e.Domain.Name) {
		return reject(reason.DomainNotAligned, "the From address is not aligned with the sending domain")
	}
	if e.Input.EnvelopeFrom != "" && !aligned(e.Input.EnvelopeFrom, e.Domain.Name) {
		return reject(reason.DomainNotAligned, "the envelope sender is not aligned with the From domain "+e.Domain.Name)
	}
	return nil
}

// ScopeGate requires the scope of the message's stream.
type ScopeGate struct{}

// Name implements Gate.
func (ScopeGate) Name() string { return "scope" }

// Check implements Gate.
func (ScopeGate) Check(_ context.Context, e *Evaluation) error {
	if s := model.StreamScope(e.Input.Stream); !e.Input.Principal.HasScope(s) {
		return reject(reason.UnauthorizedScope, "sending on the "+string(e.Input.Stream)+" stream requires the "+string(s)+" scope")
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
func (g ComplianceGate) Check(_ context.Context, e *Evaluation) error {
	if e.Input.Stream != model.StreamMarketing {
		return nil
	}
	list := strings.TrimSpace(e.Input.ListUnsubscribe)
	post := strings.TrimSpace(e.Input.ListUnsubscribePost)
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
func (g SuppressionGate) Check(ctx context.Context, e *Evaluation) error {
	found, err := g.Suppressions.FindSuppressions(ctx, e.Input.Principal.OrgID, e.Accepted(), e.Input.Stream)
	if err != nil {
		return unavailable("suppression lookup", err)
	}
	for email := range found {
		e.Refuse(email, reason.Suppressed)
	}
	return nil
}

// consume takes n units of key; a refusal carries retry_after metadata.
//
// Units are not returned when a later gate refuses the send or the limiter
// fails, and a limiter call that times out may still have consumed on the
// server. Both over-count, which fails closed; checking every limit in one
// call that consumes only if all allow is the follow-up of ADR-031.
func consume(ctx context.Context, l ports.RateLimiter, key string, limit ports.RateLimit, n int, r reason.Reason, what string) error {
	if limit.Limit <= 0 || n > limit.Limit {
		return reject(r, "this message has more recipients than the "+what+" allows ("+strconv.Itoa(max(limit.Limit, 0))+")")
	}
	d, err := l.Allow(ctx, key, limit, n)
	if err != nil {
		return unavailable("rate limiter", err)
	}
	if d.Allowed {
		return nil
	}
	return &model.RejectionError{
		Reason:   r,
		Message:  "the " + what + " is exhausted; retry after " + retryAfter(d.RetryAfter) + " seconds",
		Metadata: map[string]string{"retry_after": retryAfter(d.RetryAfter)},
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
func (g HourlyRateGate) Check(ctx context.Context, e *Evaluation) error {
	return consume(ctx, g.Limiter, "org:"+string(e.Organization.ID)+":send:hour",
		ports.RateLimit{Limit: g.HourlyLimit, Window: time.Hour}, len(e.Accepted()), reason.RateLimited, "hourly send rate")
}

// DailyQuotaGate enforces the organization's daily quota
// (Organization.DailySendQuota, recipients across all streams).
type DailyQuotaGate struct {
	// Limiter counts units.
	Limiter ports.RateLimiter
}

// Name implements Gate.
func (DailyQuotaGate) Name() string { return "daily_quota" }

// Check implements Gate.
func (g DailyQuotaGate) Check(ctx context.Context, e *Evaluation) error {
	return consume(ctx, g.Limiter, "org:"+string(e.Organization.ID)+":send:day",
		ports.RateLimit{Limit: e.Organization.DailySendQuota, Window: 24 * time.Hour}, len(e.Accepted()),
		reason.QuotaExceeded, "daily send quota")
}

// MCPBudgetGate limits the recipients an MCP credential may send to per
// hour, so an agent cannot be turned into a spam cannon.
type MCPBudgetGate struct {
	// Limiter counts units.
	Limiter ports.RateLimiter
	// Budget is the recipients per credential per hour.
	Budget int
}

// Name implements Gate.
func (MCPBudgetGate) Name() string { return "mcp_budget" }

// Check implements Gate.
func (g MCPBudgetGate) Check(ctx context.Context, e *Evaluation) error {
	p := e.Input.Principal
	if p.Kind != model.CredentialMCP {
		return nil
	}
	return consume(ctx, g.Limiter, "org:"+string(p.OrgID)+":cred:"+string(p.CredentialID)+":mcp:hour",
		ports.RateLimit{Limit: g.Budget, Window: time.Hour}, len(e.Accepted()), reason.QuotaExceeded, "MCP send budget")
}

// TrustTierGate refuses organizations whose trust tier is suspended. It
// spends nothing.
type TrustTierGate struct{}

// Name implements Gate.
func (TrustTierGate) Name() string { return "trust_tier" }

// Check implements Gate.
func (TrustTierGate) Check(_ context.Context, e *Evaluation) error {
	if e.Organization.TrustTier == model.TrustSuspended {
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
func (g ProbationGate) Check(ctx context.Context, e *Evaluation) error {
	if e.Organization.TrustTier != model.TrustProbation {
		return nil
	}
	return consume(ctx, g.Limiter, "org:"+string(e.Organization.ID)+":probation:day",
		ports.RateLimit{Limit: g.DailyCap, Window: 24 * time.Hour}, len(e.Accepted()),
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
func (g ScanGate) Check(ctx context.Context, e *Evaluation) error {
	res, err := g.Scanner.Scan(ctx, bytes.NewReader(e.Input.Content))
	if err != nil {
		return unavailable("scanner", err)
	}
	if !res.Clean {
		return reject(reason.MalwareDetected, "malware detected ("+res.Signature+"); remove the infected content")
	}
	return nil
}
