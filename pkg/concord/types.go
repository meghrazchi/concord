package concord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// SendRequest is the body of POST /v1/send/transactional.
type SendRequest struct {
	// From is the sender address; its domain must be active.
	From string `json:"from"`
	// To, Cc and Bcc are recipient addresses.
	To  []string `json:"to"`
	Cc  []string `json:"cc,omitempty"`
	Bcc []string `json:"bcc,omitempty"`
	// Subject is the message subject.
	Subject string `json:"subject"`
	// Text and HTML are the bodies; send at least one.
	Text string `json:"text,omitempty"`
	HTML string `json:"html,omitempty"`
	// Headers are extra message headers.
	Headers map[string]string `json:"headers,omitempty"`
	// Tags label the message for filtering.
	Tags []string `json:"tags,omitempty"`
	// Tracking asks for click and open tracking (true; the sending domain
	// must have turned tracking on, otherwise the call fails with
	// ErrTrackingNotReady) or switches it off (false). Nil follows the
	// stream: a message from the transactional endpoint is not tracked.
	Tracking *bool `json:"tracking,omitempty"`
	// TemplateSlug sends the published version of a template instead of
	// Subject, Text and HTML (leave those empty). Variables fill its
	// placeholders; a missing required one fails with
	// ErrTemplateVariableMissing.
	TemplateSlug string         `json:"template_slug,omitempty"`
	Variables    map[string]any `json:"variables,omitempty"`
}

// LintRequest is a draft to lint (Client.Lint). Recipients are optional.
type LintRequest struct {
	// From is the sender address.
	From string `json:"from"`
	// To and Cc are optional recipient addresses.
	To []string `json:"to,omitempty"`
	Cc []string `json:"cc,omitempty"`
	// Subject is the message subject.
	Subject string `json:"subject,omitempty"`
	// Text and HTML are the bodies; send at least one.
	Text string `json:"text,omitempty"`
	HTML string `json:"html,omitempty"`
	// Headers are extra message headers.
	Headers map[string]string `json:"headers,omitempty"`
	// Stream is "transactional" (default) or "marketing".
	Stream string `json:"stream,omitempty"`
}

// LintFinding is one content rule a draft breaks.
type LintFinding struct {
	// Rule is the stable rule code, for example "URL_SHORTENER".
	Rule string `json:"rule"`
	// Weight is added to the score once.
	Weight float64 `json:"weight"`
	// Count is how often the rule matched.
	Count int `json:"count"`
	// Summary says what the rule found; Fix says how to change the draft.
	Summary string `json:"summary"`
	Fix     string `json:"fix"`
}

// SpamScore is the external spam scorer's verdict on a draft.
type SpamScore struct {
	// Verdict is "pass", "warn", "reject" or "unavailable".
	Verdict string `json:"verdict"`
	// Score is the spam score; WarnScore and RejectScore its thresholds.
	Score       float64 `json:"score"`
	WarnScore   float64 `json:"warn_score"`
	RejectScore float64 `json:"reject_score"`
	// Symbols names the scorer rules that matched.
	Symbols []string `json:"symbols"`
}

// LintResult is the content verdict of a draft.
type LintResult struct {
	// Score is the sum of the weights of the findings.
	Score float64 `json:"score"`
	// Verdict is "pass", "warn" or "reject".
	Verdict string `json:"verdict"`
	// WarnScore and RejectScore are the organization's thresholds.
	WarnScore   float64 `json:"warn_score"`
	RejectScore float64 `json:"reject_score"`
	// Findings are the broken rules, highest weight first.
	Findings []LintFinding `json:"findings"`
	// Spam is set when the external scorer runs for the organization.
	Spam *SpamScore `json:"spam,omitempty"`
}

// Rejection is a recipient refused at intake.
type Rejection struct {
	Email  string `json:"email"`
	Reason string `json:"reason"`
}

// SendResponse is the 202 answer to Send.
type SendResponse struct {
	MessageID string      `json:"message_id"`
	Status    string      `json:"status"`
	Accepted  []string    `json:"accepted"`
	Rejected  []Rejection `json:"rejected"`
}

// Recipient is one recipient's delivery state.
type Recipient struct {
	Email        string     `json:"email"`
	Type         string     `json:"type"`
	Status       string     `json:"status"`
	LastSMTPCode int        `json:"last_smtp_code"`
	LastEventAt  *time.Time `json:"last_event_at"`
}

// Message is a sent message.
type Message struct {
	ID         string      `json:"id"`
	From       string      `json:"from"`
	Stream     string      `json:"stream"`
	Source     string      `json:"source"`
	Tags       []string    `json:"tags"`
	SizeBytes  int64       `json:"size_bytes"`
	CreatedAt  time.Time   `json:"created_at"`
	Recipients []Recipient `json:"recipients"`
}

// Event is one delivery event of a message.
type Event struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Recipient  string    `json:"recipient"`
	SMTPCode   int       `json:"smtp_code"`
	Detail     string    `json:"detail"`
	OccurredAt time.Time `json:"occurred_at"`
}

// DKIM modes of a Domain.
const (
	DKIMModeDirect    = "direct"
	DKIMModeDelegated = "delegated"
)

// Domain is a sending domain.
type Domain struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// DKIMMode is where the DKIM keys are published: DKIMModeDirect (TXT
	// records in your zone) or DKIMModeDelegated (CNAMEs into Concord's _dk
	// zone, so a key rotation needs no change in your DNS).
	DKIMMode     string     `json:"dkim_mode"`
	DKIMSelector string     `json:"dkim_selector"`
	CreatedAt    time.Time  `json:"created_at"`
	VerifiedAt   *time.Time `json:"verified_at"`
	// TrackingEnabled is whether click and open tracking is on for the
	// domain (off by default); see Client.SetDomainTracking.
	TrackingEnabled bool `json:"tracking_enabled"`
	// TrackingCertificateReady is whether the certificate of the tracking
	// host links.<domain> is installed; tracking cannot be turned on before.
	TrackingCertificateReady bool `json:"tracking_certificate_ready"`
	// BIMILogoURL and BIMICertificateURL are the BIMI settings of the domain
	// (empty when not set); see Client.SetDomainBIMI.
	BIMILogoURL        string `json:"bimi_logo_url"`
	BIMICertificateURL string `json:"bimi_certificate_url"`
	// OwnershipInherited is whether a verified parent domain of your
	// organization satisfies the ownership record (setting
	// domains.inherit_parent_ownership); the other records are still needed.
	OwnershipInherited bool `json:"ownership_inherited"`
	// PausedReason is "ownership_lost" when Concord paused the domain because
	// its ownership record was missing for 72 hours; resume it once the
	// record is back. Empty otherwise.
	PausedReason string `json:"paused_reason"`
}

// UnmarshalJSON accepts either a full domain object or a bare domain name
// string (as in verification results).
func (d *Domain) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &d.Name); err != nil {
			return fmt.Errorf("concord: decode domain name: %w", err)
		}
		return nil
	}
	type plain Domain
	if err := json.Unmarshal(data, (*plain)(d)); err != nil {
		return fmt.Errorf("concord: decode domain: %w", err)
	}
	return nil
}

// DNSRecord is one record of a domain's DNS plan.
type DNSRecord struct {
	Purpose  string `json:"purpose"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Value    string `json:"value"`
	Priority int    `json:"priority"`
	TTL      int    `json:"ttl"`
	Required bool   `json:"required"`
}

// DNSPlan lists the records to publish for a domain.
type DNSPlan struct {
	Records []DNSRecord `json:"records"`
	// BIMINotice says why the plan has no BIMI record although the domain
	// has a BIMI logo URL (DMARC is not enforced yet); empty otherwise.
	BIMINotice string `json:"bimi_notice"`
}

// DNSCheck is the verification result for one record.
type DNSCheck struct {
	Record    string    `json:"record"`
	Status    string    `json:"status"`
	Observed  []string  `json:"observed"`
	Fix       string    `json:"fix"`
	CheckedAt time.Time `json:"checked_at"`
}

// VerifyResult is the answer to VerifyDomain.
type VerifyResult struct {
	Domain Domain     `json:"domain"`
	Checks []DNSCheck `json:"checks"`
}

// DKIMKey describes one DKIM key of a domain (never the key itself).
// Status is "pending" (published, not signing yet), "active" (signing) or
// "retired" (still published until it is erased).
type DKIMKey struct {
	Selector    string     `json:"selector"`
	Algorithm   string     `json:"algorithm"`
	Status      string     `json:"status"`
	CreatedAt   *time.Time `json:"created_at"`
	ActivatedAt *time.Time `json:"activated_at"`
	RetiredAt   *time.Time `json:"retired_at"`
}

// DKIMRotation is the answer to RotateDKIM: the domain, its DKIM keys
// including the new pending set, and the DNS plan to publish.
type DKIMRotation struct {
	Domain   Domain      `json:"domain"`
	DKIMKeys []DKIMKey   `json:"dkim_keys"`
	Records  []DNSRecord `json:"records"`
}

// Suppression is a recipient blocked from receiving mail.
type Suppression struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Stream    string    `json:"stream"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

// CreateSuppressionRequest is the body of POST /v1/suppressions.
type CreateSuppressionRequest struct {
	Email  string `json:"email"`
	Stream string `json:"stream,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// SuppressionCheck is the answer to CheckSuppression.
type SuppressionCheck struct {
	Suppressed bool       `json:"suppressed"`
	Reason     string     `json:"reason"`
	Since      *time.Time `json:"since"`
}

// Credential is an API key's metadata. The secret is never part of it.
type Credential struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Kind        string     `json:"kind"`
	KeyPrefix   string     `json:"key_prefix"`
	Scopes      []string   `json:"scopes"`
	DomainID    string     `json:"domain_id"`
	AllowedFrom string     `json:"allowed_from"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	RevokedAt   *time.Time `json:"revoked_at"`
}

// CreateCredentialRequest is the body of POST /v1/credentials.
type CreateCredentialRequest struct {
	// Name labels the key.
	Name string `json:"name"`
	// Kind is live, test, smtp or mcp.
	Kind string `json:"kind"`
	// Scopes the key may use.
	Scopes []string `json:"scopes"`
	// DomainID optionally restricts the key to one domain.
	DomainID string `json:"domain_id,omitempty"`
	// AllowedFrom optionally restricts the From address.
	AllowedFrom string `json:"allowed_from,omitempty"`
}

// CreatedCredential is returned once when a key is created.
type CreatedCredential struct {
	Credential Credential `json:"credential"`
	// Secret is the full key. It is shown only now; store it securely.
	Secret string `json:"secret"`
}

// String redacts the secret in %v and %s output. GoString and LogValue do the
// same for %#v and slog. encoding/json still emits the Secret field, so never
// marshal this value into logs.
func (c CreatedCredential) String() string {
	return "CreatedCredential{id: " + c.Credential.ID + ", secret: [REDACTED]}"
}

// GoString redacts the secret in %#v output.
func (c CreatedCredential) GoString() string { return c.String() }

// LogValue redacts the secret when the value is logged with log/slog.
func (c CreatedCredential) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", c.Credential.ID), slog.String("secret", "[REDACTED]"))
}

// ToolResult is the answer to InvokeTool.
type ToolResult struct {
	// Content is the tool output as returned by the server.
	Content json.RawMessage `json:"content"`
	// IsError is true when the tool failed; see Reason and Fix.
	IsError bool `json:"is_error"`
	// Reason is the stable error code when IsError is true.
	Reason string `json:"reason,omitempty"`
	// Fix tells the caller how to correct the call.
	Fix string `json:"fix,omitempty"`
}

// Page is one page of a list endpoint.
type Page[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor"`
}

// ListOptions control paging. A nil value means defaults.
type ListOptions struct {
	// Limit is the page size (server default 50, maximum 100).
	Limit int
	// Cursor resumes from a previous Page.NextCursor.
	Cursor string
}

// SuppressionListOptions filter and page ListSuppressions.
type SuppressionListOptions struct {
	ListOptions
	// Email filters to one address.
	Email string
	// Stream filters to one stream.
	Stream string
}

// CredentialListOptions filter and page ListCredentials.
type CredentialListOptions struct {
	ListOptions
	// IncludeRevoked also returns revoked keys.
	IncludeRevoked bool
}

// rawJSON captures a response body verbatim.
type rawJSON []byte

// UnmarshalJSON implements json.Unmarshaler.
func (r *rawJSON) UnmarshalJSON(b []byte) error {
	*r = append((*r)[:0], b...)
	return nil
}
