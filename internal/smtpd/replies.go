package smtpd

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/emersion/go-smtp"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Replies used by the session outside the reason table. Messages are fixed
// strings: no reply ever echoes core messages or internal details.
var (
	errAuthRequired       = &smtp.SMTPError{Code: 530, EnhancedCode: smtp.EnhancedCode{5, 7, 0}, Message: "Authentication required"}
	errTLSRequired        = &smtp.SMTPError{Code: 530, EnhancedCode: smtp.EnhancedCode{5, 7, 0}, Message: "Must issue a STARTTLS command first"}
	errAuthInvalid        = &smtp.SMTPError{Code: 535, EnhancedCode: smtp.EnhancedCode{5, 7, 8}, Message: "Authentication credentials invalid"}
	errAuthLocked         = &smtp.SMTPError{Code: 454, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Too many failed authentication attempts, try again later"}
	errKeyBusy            = &smtp.SMTPError{Code: 454, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Too many connections for this key, try again later"}
	errAuthTempFail       = &smtp.SMTPError{Code: 454, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Temporary authentication failure, try again later"}
	errAuthMech           = &smtp.SMTPError{Code: 504, EnhancedCode: smtp.EnhancedCode{5, 5, 4}, Message: "Unsupported authentication mechanism"}
	errAuthSyntax         = &smtp.SMTPError{Code: 501, EnhancedCode: smtp.EnhancedCode{5, 5, 2}, Message: "Malformed authentication exchange"}
	errNullSender         = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 7}, Message: "A sender address is required for submission"}
	errBadSender          = &smtp.SMTPError{Code: 501, EnhancedCode: smtp.EnhancedCode{5, 1, 7}, Message: "Invalid sender address"}
	errBadRecipient       = &smtp.SMTPError{Code: 501, EnhancedCode: smtp.EnhancedCode{5, 1, 3}, Message: "Invalid recipient address"}
	errTransferAborted    = &smtp.SMTPError{Code: 421, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Message transfer aborted, reconnect"}
	errTooManyMsgs        = &smtp.SMTPError{Code: 421, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Too many messages on this connection, reconnect"}
	errBareLineEnd        = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "Bare CR or LF line endings are not accepted, use CRLF"}
	errBadControl         = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "Invalid or repeated X-Concord control header"}
	errHeaderSize         = &smtp.SMTPError{Code: 552, EnhancedCode: smtp.EnhancedCode{5, 3, 4}, Message: "Header section too large"}
	errRelayTLSRequired   = &smtp.SMTPError{Code: 530, EnhancedCode: smtp.EnhancedCode{5, 7, 0}, Message: "TLS with a client certificate is required"}
	errRelayClientRefused = &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Client certificate refused"}
	errTempFailure        = &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Temporary failure, try again later"}
)

// replyTable is the reason -> SMTP reply mapping of docs/SMTP.md §4 and the
// module contract. Reasons not listed fall back to the shared table in
// internal/platform/reason, and unknown ones to 451 4.3.0.
var replyTable = map[reason.Reason]smtp.SMTPError{
	reason.Unauthenticated:     {Code: 535, EnhancedCode: smtp.EnhancedCode{5, 7, 8}, Message: "Authentication credentials invalid"},
	reason.UnauthorizedScope:   {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Key is not allowed to send this message"},
	reason.DomainNotVerified:   {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Sender domain is not verified"},
	reason.DomainNotAligned:    {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Sender address is not allowed for this key"},
	reason.DomainInUse:         {Code: 554, EnhancedCode: smtp.EnhancedCode{5, 0, 0}, Message: "Domain is in use"},
	reason.Suppressed:          {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "Recipient is suppressed"},
	reason.InvalidRecipient:    {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 3}, Message: "Invalid recipient address"},
	reason.InvalidArgument:     {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "Invalid message or envelope"},
	reason.MessageTooLarge:     {Code: 552, EnhancedCode: smtp.EnhancedCode{5, 3, 4}, Message: "Message too large"},
	reason.RateLimited:         {Code: 452, EnhancedCode: smtp.EnhancedCode{4, 7, 1}, Message: "Rate limit exceeded, try again later"},
	reason.QuotaExceeded:       {Code: 452, EnhancedCode: smtp.EnhancedCode{4, 7, 1}, Message: "Sending quota exceeded, try again later"},
	reason.SendingPaused:       {Code: 452, EnhancedCode: smtp.EnhancedCode{4, 7, 1}, Message: "Sending is paused, try again later"},
	reason.Unavailable:         {Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Temporary failure, try again later"},
	reason.Internal:            {Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Temporary failure, try again later"},
	reason.MalwareDetected:     {Code: 554, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Message rejected: malware detected"},
	reason.ContentRejected:     {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "Message content rejected"},
	reason.ComplianceMissing:   {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Required compliance headers are missing"},
	reason.SpamScoreTooHigh:    {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Message rejected by content policy"},
	reason.IdempotencyConflict: {Code: 554, EnhancedCode: smtp.EnhancedCode{5, 0, 0}, Message: "Idempotency key reused with a different message"},
}

// maxRetryAfter caps the retry hint echoed in replies (one day).
const maxRetryAfter = 86400

// ReplyFor returns the SMTP reply for a core reason code. metadata may carry
// "retry_after" (seconds), which is appended to temporary replies. The reply
// text is fixed per reason and never contains core messages.
func ReplyFor(r reason.Reason, metadata map[string]string) *smtp.SMTPError {
	reply, ok := replyTable[r]
	if !ok {
		info, known := reason.Lookup(r)
		if !known {
			return replyCopy(errTempFailure)
		}
		reply = smtp.SMTPError{
			Code:         info.SMTP.Code,
			EnhancedCode: parseEnhanced(info.SMTP.Enhanced),
			Message:      "Transaction failed",
		}
	}
	if reply.Code/100 == 4 {
		if secs, err := strconv.Atoi(metadata["retry_after"]); err == nil && secs > 0 && secs <= maxRetryAfter {
			reply.Message += " (retry after " + strconv.Itoa(secs) + " seconds)"
		}
	}
	return &reply
}

// errorReply converts an error from a core call or the local pipeline into
// the SMTP reply to send. SMTP errors pass through unchanged.
func errorReply(err error) *smtp.SMTPError {
	var serr *smtp.SMTPError
	if errors.As(err, &serr) {
		return serr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return replyCopy(errTempFailure)
	}
	if r, md, ok := reason.FromError(err); ok {
		return ReplyFor(r, md)
	}
	return replyCopy(errTempFailure)
}

func replyCopy(e *smtp.SMTPError) *smtp.SMTPError {
	c := *e
	return &c
}

// parseEnhanced parses "x.y.z"; malformed input yields EnhancedCodeNotSet so
// go-smtp derives a generic code from the reply class.
func parseEnhanced(s string) smtp.EnhancedCode {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return smtp.EnhancedCodeNotSet
	}
	var out smtp.EnhancedCode
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 999 {
			return smtp.EnhancedCodeNotSet
		}
		out[i] = n
	}
	return out
}
