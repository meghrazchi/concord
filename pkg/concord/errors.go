package concord

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Error is a failed API call decoded from an RFC 9457 problem document.
//
// Branch on Reason (stable) or use errors.Is with the Err* sentinels; never
// match on Detail text.
type Error struct {
	// Status is the HTTP status code.
	Status int
	// Reason is the stable machine-readable code, for example "SUPPRESSED".
	Reason string
	// Title is the short problem title.
	Title string
	// Detail is the human-readable explanation, including how to fix it.
	Detail string
	// Field names the offending request field for validation errors.
	Field string
	// RequestID is the X-Request-Id of the failed call; quote it to support.
	RequestID string
	// RetryAfter is the server-requested wait for 429 and 503, zero otherwise.
	RetryAfter time.Duration
	// ContentRules are the content rule codes behind CONTENT_REJECTED; run
	// Client.Lint on the message for the fix of each.
	ContentRules []string
}

// Error implements error. It never contains credentials or request bodies.
func (e *Error) Error() string {
	var message strings.Builder
	message.WriteString("concord: ")
	message.WriteString(strconv.Itoa(e.Status))
	if e.Reason != "" {
		message.WriteString(" ")
		message.WriteString(e.Reason)
	}
	if e.Detail != "" {
		message.WriteString(": ")
		message.WriteString(e.Detail)
	} else if e.Title != "" {
		message.WriteString(": ")
		message.WriteString(e.Title)
	}
	if e.Field != "" {
		fmt.Fprintf(&message, " (field %s)", e.Field)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&message, " [request_id=%s]", e.RequestID)
	}
	return message.String()
}

// Is makes errors.Is(err, concord.ErrSuppressed) match on Reason. A target
// with an empty Reason matches on Status alone.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok || t == nil {
		return false
	}
	if t.Reason != "" {
		return t.Reason == e.Reason
	}
	return t.Status != 0 && t.Status == e.Status
}

// Temporary reports whether retrying the same request later may succeed.
func (e *Error) Temporary() bool {
	return e.Status == 429 || e.Status == 503
}

// Sentinels for errors.Is, one per reason code in docs/API.md section 2.
var (
	ErrUnauthenticated          = &Error{Reason: "UNAUTHENTICATED"}             // ErrUnauthenticated: missing or revoked key.
	ErrUnauthorizedScope        = &Error{Reason: "UNAUTHORIZED_SCOPE"}          // ErrUnauthorizedScope: key lacks the scope.
	ErrInvalidArgument          = &Error{Reason: "INVALID_ARGUMENT"}            // ErrInvalidArgument: malformed request.
	ErrInvalidRecipient         = &Error{Reason: "INVALID_RECIPIENT"}           // ErrInvalidRecipient: bad address.
	ErrMessageTooLarge          = &Error{Reason: "MESSAGE_TOO_LARGE"}           // ErrMessageTooLarge: over the size limit.
	ErrNotFound                 = &Error{Reason: "NOT_FOUND"}                   // ErrNotFound: no such resource.
	ErrAlreadyExists            = &Error{Reason: "ALREADY_EXISTS"}              // ErrAlreadyExists: duplicate resource.
	ErrIdempotencyConflict      = &Error{Reason: "IDEMPOTENCY_CONFLICT"}        // ErrIdempotencyConflict: key reused with another body.
	ErrDomainNotVerified        = &Error{Reason: "DOMAIN_NOT_VERIFIED"}         // ErrDomainNotVerified: sender domain not active.
	ErrDomainNotAligned         = &Error{Reason: "DOMAIN_NOT_ALIGNED"}          // ErrDomainNotAligned: From does not align.
	ErrDomainInUse              = &Error{Reason: "DOMAIN_IN_USE"}               // ErrDomainInUse: domain still has mailboxes, aliases or routes.
	ErrDomainAlreadyVerified    = &Error{Reason: "DOMAIN_ALREADY_VERIFIED"}     // ErrDomainAlreadyVerified: another organization verified the name; open a dispute.
	ErrDisputeState             = &Error{Reason: "DISPUTE_STATE_CONFLICT"}      // ErrDisputeState: the dispute's state or evidence does not allow the decision.
	ErrLeaseStale               = &Error{Reason: "LEASE_STALE"}                 // ErrLeaseStale: the lease of a scheduled run was replaced.
	ErrScheduleState            = &Error{Reason: "SCHEDULE_STATE_CONFLICT"}     // ErrScheduleState: the schedule status does not allow the change.
	ErrCampaignState            = &Error{Reason: "CAMPAIGN_STATE_CONFLICT"}     // ErrCampaignState: the campaign status does not allow the change.
	ErrSettingOutOfRange        = &Error{Reason: "SETTING_OUT_OF_RANGE"}        // ErrSettingOutOfRange: the value is outside the plan's allowed range.
	ErrSettingNotEditable       = &Error{Reason: "SETTING_NOT_EDITABLE"}        // ErrSettingNotEditable: the catalog does not let the caller change the setting.
	ErrBillingNotEnabled        = &Error{Reason: "BILLING_NOT_ENABLED"}         // ErrBillingNotEnabled: this deployment has no hosted billing.
	ErrPlanNotPurchasable       = &Error{Reason: "PLAN_NOT_PURCHASABLE"}        // ErrPlanNotPurchasable: the plan has no price for the interval.
	ErrBillingByInvoice         = &Error{Reason: "BILLING_BY_INVOICE"}          // ErrBillingByInvoice: the organization pays by invoice only; staff arrange it.
	ErrCreditGrantTooLarge      = &Error{Reason: "CREDIT_GRANT_TOO_LARGE"}      // ErrCreditGrantTooLarge: a gift above the per-grant limit.
	ErrCreditEntryNotReversible = &Error{Reason: "CREDIT_ENTRY_NOT_REVERSIBLE"} // ErrCreditEntryNotReversible: the ledger entry cannot be reversed.
	ErrTrackingNotReady         = &Error{Reason: "TRACKING_NOT_READY"}          // ErrTrackingNotReady: tracking host not verified or certificate not installed.
	ErrTemplateInvalid          = &Error{Reason: "TEMPLATE_INVALID"}            // ErrTemplateInvalid: the template does not compile, breaks a limit or renders unsafe HTML.
	ErrTemplateNotFound         = &Error{Reason: "TEMPLATE_NOT_FOUND"}          // ErrTemplateNotFound: no such template, or no published version.
	ErrTemplateVariableMissing  = &Error{Reason: "TEMPLATE_VARIABLE_MISSING"}   // ErrTemplateVariableMissing: a required variable was not sent.
	ErrSuppressed               = &Error{Reason: "SUPPRESSED"}                  // ErrSuppressed: recipient is suppressed.
	ErrQuotaExceeded            = &Error{Reason: "QUOTA_EXCEEDED"}              // ErrQuotaExceeded: plan quota used up.
	ErrRateLimited              = &Error{Reason: "RATE_LIMITED"}                // ErrRateLimited: slow down and retry.
	ErrSendingPaused            = &Error{Reason: "SENDING_PAUSED"}              // ErrSendingPaused: circuit breaker tripped.
	ErrMalwareDetected          = &Error{Reason: "MALWARE_DETECTED"}            // ErrMalwareDetected: attachment rejected.
	ErrContentRejected          = &Error{Reason: "CONTENT_REJECTED"}            // ErrContentRejected: content policy failure.
	ErrComplianceMissing        = &Error{Reason: "COMPLIANCE_MISSING"}          // ErrComplianceMissing: required footer or header absent.
	ErrSpamScoreTooHigh         = &Error{Reason: "SPAM_SCORE_TOO_HIGH"}         // ErrSpamScoreTooHigh: content looks like spam.
	ErrUnavailable              = &Error{Reason: "UNAVAILABLE"}                 // ErrUnavailable: temporary outage.
	ErrInternal                 = &Error{Reason: "INTERNAL"}                    // ErrInternal: server fault.
)
