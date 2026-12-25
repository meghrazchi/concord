// Package reason is the single table of stable error reason codes shared by
// every Concord surface.
//
// The Mail Core returns failures as Connect errors carrying a
// google.rpc.ErrorInfo detail whose Reason is one of the codes below and whose
// Domain is "concord.dev". Adapters translate the same code into an HTTP
// problem document (concord-api), an SMTP reply with an enhanced status code
// (concord-smtp), or a tool error (concord-mcp). Never copy this table: import
// it. Sources: docs/DELIVERABILITY.md §2, docs/API.md §2, docs/SMTP.md §4.
package reason

import (
	"net/http"
	"slices"

	"connectrpc.com/connect"
)

// Domain is the google.rpc.ErrorInfo domain of every Concord error.
const Domain = "concord.dev"

// Reason is a stable, machine-readable failure code. Clients may branch on it.
type Reason string

// Reason codes. Adding a code is backwards compatible; renaming or removing one
// is a breaking API change.
const (
	Unauthenticated   Reason = "UNAUTHENTICATED"
	UnauthorizedScope Reason = "UNAUTHORIZED_SCOPE"
	// MFARequired: the organization requires a second factor the session did not present.
	MFARequired Reason = "MFA_REQUIRED"
	// IPNotAllowed: the client address is outside the organization's IP allowlist.
	IPNotAllowed Reason = "IP_NOT_ALLOWED"
	// SSORequired: the organization requires sign-in through its identity provider.
	SSORequired         Reason = "SSO_REQUIRED"
	InvalidArgument     Reason = "INVALID_ARGUMENT"
	InvalidRecipient    Reason = "INVALID_RECIPIENT"
	MessageTooLarge     Reason = "MESSAGE_TOO_LARGE"
	NotFound            Reason = "NOT_FOUND"
	AlreadyExists       Reason = "ALREADY_EXISTS"
	IdempotencyConflict Reason = "IDEMPOTENCY_CONFLICT"
	DomainNotVerified   Reason = "DOMAIN_NOT_VERIFIED"
	DomainNotAligned    Reason = "DOMAIN_NOT_ALIGNED"
	DomainInUse         Reason = "DOMAIN_IN_USE"
	// DomainAlreadyVerified: another organization already verified the name.
	DomainAlreadyVerified Reason = "DOMAIN_ALREADY_VERIFIED"
	// DisputeState: the dispute's state or evidence does not allow the decision.
	DisputeState     Reason = "DISPUTE_STATE_CONFLICT"
	LeaseStale       Reason = "LEASE_STALE"
	ScheduleState    Reason = "SCHEDULE_STATE_CONFLICT"
	CampaignState    Reason = "CAMPAIGN_STATE_CONFLICT"
	TrackingNotReady Reason = "TRACKING_NOT_READY"
	// SettingOutOfRange: a settings value is outside the range the plan allows.
	SettingOutOfRange Reason = "SETTING_OUT_OF_RANGE"
	// SettingNotEditable: the catalog does not let the caller change this setting.
	SettingNotEditable Reason = "SETTING_NOT_EDITABLE"
	TemplateInvalid    Reason = "TEMPLATE_INVALID"
	TemplateNotFound   Reason = "TEMPLATE_NOT_FOUND"
	// TemplateVariableMissing: a send did not supply every variable of the template.
	TemplateVariableMissing Reason = "TEMPLATE_VARIABLE_MISSING"
	Suppressed              Reason = "SUPPRESSED"
	QuotaExceeded           Reason = "QUOTA_EXCEEDED"
	RateLimited             Reason = "RATE_LIMITED"
	SendingPaused           Reason = "SENDING_PAUSED"
	MalwareDetected         Reason = "MALWARE_DETECTED"
	ContentRejected         Reason = "CONTENT_REJECTED"
	ComplianceMissing       Reason = "COMPLIANCE_MISSING"
	SpamScoreTooHigh        Reason = "SPAM_SCORE_TOO_HIGH"
	// BillingNotEnabled: this deployment has no billing provider that hosts payment pages.
	BillingNotEnabled Reason = "BILLING_NOT_ENABLED"
	// PlanNotPurchasable: the plan cannot be bought through checkout.
	PlanNotPurchasable Reason = "PLAN_NOT_PURCHASABLE"
	// BillingByInvoice: the organization is billed by invoice, not on a payment page.
	BillingByInvoice Reason = "BILLING_BY_INVOICE"
	// CreditGrantTooLarge: a gift credit above billing.max_gift_credit_per_grant.
	CreditGrantTooLarge Reason = "CREDIT_GRANT_TOO_LARGE"
	// CreditEntryNotReversible: the ledger entry cannot be reversed (it is a
	// reversal, an expiry or a usage entry, or it was reversed already).
	CreditEntryNotReversible Reason = "CREDIT_ENTRY_NOT_REVERSIBLE"
	Unavailable              Reason = "UNAVAILABLE"
	Internal                 Reason = "INTERNAL"
)

// SMTPReply is an SMTP reply code with its RFC 3463 enhanced status code.
type SMTPReply struct {
	// Code is the three-digit SMTP reply code, for example 550.
	Code int
	// Enhanced is the RFC 3463 enhanced status code, for example "5.7.1".
	Enhanced string
}

// Temporary reports whether the reply is a transient (4xx) failure.
func (r SMTPReply) Temporary() bool { return r.Code >= 400 && r.Code < 500 }

// Info describes how one reason code is presented on every surface.
type Info struct {
	// Reason is the code itself.
	Reason Reason
	// Code is the Connect (gRPC) status code returned by the Mail Core.
	Code connect.Code
	// HTTPStatus is the status used in REST problem documents.
	HTTPStatus int
	// SMTP is the submission-server reply.
	SMTP SMTPReply
	// Retryable reports whether the same request may succeed later without
	// changes (after Retry-After or with backoff).
	Retryable bool
	// Fix is a default, human-readable sentence telling the caller what to do.
	// Use cases may return a more specific message.
	Fix string
}

var (
	smtpBadCredentials   = SMTPReply{Code: 535, Enhanced: "5.7.8"}
	smtpPolicy           = SMTPReply{Code: 550, Enhanced: "5.7.1"}
	smtpBadRecipient     = SMTPReply{Code: 550, Enhanced: "5.1.3"}
	smtpBadArguments     = SMTPReply{Code: 501, Enhanced: "5.5.4"}
	smtpTooLarge         = SMTPReply{Code: 552, Enhanced: "5.3.4"}
	smtpPermanentOther   = SMTPReply{Code: 554, Enhanced: "5.0.0"}
	smtpMalware          = SMTPReply{Code: 554, Enhanced: "5.7.1"}
	smtpTryLaterPolicy   = SMTPReply{Code: 451, Enhanced: "4.7.1"}
	smtpTryLaterInternal = SMTPReply{Code: 451, Enhanced: "4.3.0"}
)

// table is ordered as in docs/API.md §2; keep it sorted that way.
var table = []Info{
	{
		Unauthenticated, connect.CodeUnauthenticated, http.StatusUnauthorized, smtpBadCredentials, false,
		"Send a valid, unrevoked key in the Authorization header as \"Bearer <key>\".",
	},
	{
		UnauthorizedScope, connect.CodePermissionDenied, http.StatusForbidden, smtpPolicy, false,
		"Use a key whose scopes include this operation, or ask an organization admin to grant the scope.",
	},
	{
		MFARequired, connect.CodePermissionDenied, http.StatusForbidden, smtpPolicy, false,
		"The organization requires a second factor: add an authenticator app or a passkey to your account, then try again.",
	},
	{
		IPNotAllowed, connect.CodePermissionDenied, http.StatusForbidden, smtpPolicy, false,
		"Call from an address in the organization's IP allowlist, or ask an owner to add this network to security.ip_allowlist.",
	},
	{
		SSORequired, connect.CodePermissionDenied, http.StatusForbidden, smtpPolicy, false,
		"The organization requires single sign-on: sign out and sign in with your identity provider.",
	},
	{
		InvalidArgument, connect.CodeInvalidArgument, http.StatusBadRequest, smtpBadArguments, false,
		"Correct the request fields named in the error detail and send it again.",
	},
	{
		InvalidRecipient, connect.CodeInvalidArgument, http.StatusBadRequest, smtpBadRecipient, false,
		"Fix the recipient address: it must be a valid address on a domain that accepts mail.",
	},
	{
		// InvalidArgument, not ResourceExhausted: the request must change, and
		// clients treat ResourceExhausted as "retry later".
		MessageTooLarge, connect.CodeInvalidArgument, http.StatusRequestEntityTooLarge, smtpTooLarge, false,
		"Reduce the message size (body and attachments) below the organization's limit, 25 MB by default.",
	},
	{
		NotFound, connect.CodeNotFound, http.StatusNotFound, smtpPermanentOther, false,
		"Check the identifier: the resource does not exist in this organization.",
	},
	{
		AlreadyExists, connect.CodeAlreadyExists, http.StatusConflict, smtpPermanentOther, false,
		"The resource already exists; fetch it instead of creating it again.",
	},
	{
		IdempotencyConflict, connect.CodeAborted, http.StatusConflict, smtpPermanentOther, false,
		"Reuse an idempotency key only with an identical request body, or use a new key for a new request.",
	},
	{
		DomainNotVerified, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Publish the records from the domain's DNS plan and verify the domain before sending from it.",
	},
	{
		DomainNotAligned, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Send from an address on a verified domain owned by your organization (and allowed for this key).",
	},
	{
		// 409, not 422: the request is fine, the state of the domain
		// refuses it until the caller changes that state.
		DomainInUse, connect.CodeFailedPrecondition, http.StatusConflict, smtpPermanentOther,
		false,
		"Delete the domain's mailboxes, aliases and inbound routes first, then delete the domain.",
	},
	{
		// 409 like DomainInUse: the request is fine, the state of the name
		// refuses it. The answer is the same whichever organization owns the
		// name, so it is not an oracle for who that is.
		DomainAlreadyVerified, connect.CodeFailedPrecondition, http.StatusConflict, smtpPermanentOther, false,
		"The name already belongs to a verified domain. Add a domain you own, or open a dispute (POST /v1/domain-disputes) and publish the token it returns.",
	},
	{
		DisputeState, connect.CodeFailedPrecondition, http.StatusConflict, smtpPermanentOther, false,
		"The dispute is already resolved, or the published tokens do not decide it: read the dispute, ask for more evidence and decide again.",
	},
	{
		// Aborted, not FailedPrecondition: the caller (concord-scheduler)
		// holds a claim that another claim replaced, and drops it.
		LeaseStale, connect.CodeAborted, http.StatusConflict, smtpPermanentOther, false,
		"The lease epoch is no longer the schedule's: another scheduler claimed it, or it was paused or canceled; drop this run.",
	},
	{
		ScheduleState, connect.CodeFailedPrecondition, http.StatusConflict, smtpPermanentOther, false,
		"The schedule's status does not allow this change; read it, then pause, resume or cancel only from a status that allows it.",
	},
	{
		CampaignState, connect.CodeFailedPrecondition, http.StatusConflict, smtpPermanentOther, false,
		"The campaign's status does not allow this change; read it first: only a draft can be edited, and a finished (completed, canceled or failed) campaign cannot be scheduled, paused, resumed or canceled again.",
	},
	{
		SettingOutOfRange, connect.CodeFailedPrecondition, 422, smtpBadArguments, false,
		"Send a value inside the range named in the error detail: the plan's allowed range for this setting.",
	},
	{
		SettingNotEditable, connect.CodePermissionDenied, http.StatusForbidden, smtpPolicy, false,
		"The catalog does not let organizations change this setting, or a staff override is in force; the error detail names the source.",
	},
	{
		BillingNotEnabled, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Billing is not turned on for this deployment, so there is no hosted payment page to open.",
	},
	{
		PlanNotPurchasable, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Choose a plan that is sold through checkout: the free and restricted plans are not, and a plan needs a price before it is.",
	},
	{
		BillingByInvoice, connect.CodeFailedPrecondition, http.StatusConflict, smtpPermanentOther, false,
		"The organization is billed by invoice with net terms, so checkout is not offered; contact support to change the plan.",
	},
	{
		CreditGrantTooLarge, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Grant at most billing.max_gift_credit_per_grant in one grant, or grant it in several steps with a ticket for each.",
	},
	{
		CreditEntryNotReversible, connect.CodeFailedPrecondition, http.StatusConflict, smtpPermanentOther, false,
		"Only a gift or a purchase that was not reversed yet can be reversed: read the ledger and reverse the original entry once.",
	},
	{
		TrackingNotReady, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Publish the links.<domain> CNAME of the domain's DNS plan and verify the domain; tracking also needs the " +
			"platform to have installed the certificate for that host.",
	},
	{
		TemplateInvalid, connect.CodeInvalidArgument, 422, smtpBadArguments, false,
		"Fix the template source named in the error detail: it does not compile, breaks a sandbox limit or renders unsafe HTML.",
	},
	{
		TemplateNotFound, connect.CodeNotFound, http.StatusNotFound, smtpPermanentOther, false,
		"Check the template ID or slug, and publish a version of the template before sending with it.",
	},
	{
		TemplateVariableMissing, connect.CodeInvalidArgument, 422, smtpBadArguments, false,
		"Send a value for each variable named in the error detail (null counts as a value).",
	},
	{
		Suppressed, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Do not send to this recipient: it is on a suppression list (bounce, complaint or unsubscribe).",
	},
	{
		QuotaExceeded, connect.CodeResourceExhausted, http.StatusTooManyRequests, smtpTryLaterPolicy, true,
		"Retry after the quota window resets, or ask to raise the organization's sending quota.",
	},
	{
		RateLimited, connect.CodeResourceExhausted, http.StatusTooManyRequests, smtpTryLaterPolicy, true,
		"Slow down and retry after the Retry-After interval.",
	},
	{
		SendingPaused, connect.CodeResourceExhausted, http.StatusTooManyRequests, smtpTryLaterPolicy, true,
		"Sending is paused for this domain or stream by a circuit breaker; retry later and check deliverability health.",
	},
	{
		MalwareDetected, connect.CodeFailedPrecondition, 422, smtpMalware, false,
		"Remove the infected or disallowed attachment; do not retry the message unchanged.",
	},
	{
		ContentRejected, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Change the content flagged by the content rules; do not retry the message unchanged.",
	},
	{
		ComplianceMissing, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Add the required unsubscribe headers, physical address and consent provenance for marketing mail.",
	},
	{
		SpamScoreTooHigh, connect.CodeFailedPrecondition, 422, smtpPolicy, false,
		"Reduce spam signals (links, wording, reputation of linked domains) and send again.",
	},
	{
		Unavailable, connect.CodeUnavailable, http.StatusServiceUnavailable, smtpTryLaterInternal, true,
		"A required service is temporarily unavailable; retry with exponential backoff.",
	},
	{
		Internal, connect.CodeInternal, http.StatusInternalServerError, smtpTryLaterInternal, true,
		"An internal error occurred; retry with backoff and contact support with the request ID if it persists.",
	},
}

var index = func() map[Reason]Info {
	m := make(map[Reason]Info, len(table))
	for _, i := range table {
		m[i.Reason] = i
	}
	return m
}()

// Lookup returns the table entry for r.
func Lookup(r Reason) (Info, bool) {
	i, ok := index[r]
	return i, ok
}

// MustInfo returns the table entry for r, or the INTERNAL entry when r is not
// a known reason. It never fails, so adapters can always render a response.
func MustInfo(r Reason) Info {
	if i, ok := index[r]; ok {
		return i
	}
	return index[Internal]
}

// All returns every entry in documentation order. The slice is a copy.
func All() []Info { return slices.Clone(table) }

// Parse returns the Reason for s if s is a known code.
func Parse(s string) (Reason, bool) {
	r := Reason(s)
	_, ok := index[r]
	return r, ok
}

// Valid reports whether r is a known code.
func (r Reason) Valid() bool {
	_, ok := index[r]
	return ok
}

// String returns the code.
func (r Reason) String() string { return string(r) }

// Info returns the table entry for r (INTERNAL for unknown codes).
func (r Reason) Info() Info { return MustInfo(r) }
