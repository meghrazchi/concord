package webmail

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// JMAP capability URIs (RFC 8620, 8621) the proxy lets through.
const (
	CapabilityCore       = "urn:ietf:params:jmap:core"
	CapabilityMail       = "urn:ietf:params:jmap:mail"
	CapabilitySubmission = "urn:ietf:params:jmap:submission"
)

// allowedCapabilities are the only capabilities a request may use and the
// session advertises. Sieve, contacts, calendars and Stalwart's own
// extensions are not part of webmail yet.
var allowedCapabilities = map[string]bool{
	CapabilityCore: true, CapabilityMail: true, CapabilitySubmission: true,
}

// allowedMethods are the JMAP methods a request may call. Identity/set is
// absent on purpose: identities come from the mailbox and its aliases, so a
// client cannot invent a sending identity. Email/copy is listed because the
// account check below covers its source account.
var allowedMethods = map[string]bool{
	"Core/echo":   true,
	"Blob/get":    true,
	"Mailbox/get": true, "Mailbox/changes": true, "Mailbox/query": true, "Mailbox/queryChanges": true, "Mailbox/set": true,
	"Thread/get": true, "Thread/changes": true,
	"Email/get": true, "Email/changes": true, "Email/query": true, "Email/queryChanges": true,
	"Email/set": true, "Email/copy": true, "Email/import": true, "Email/parse": true,
	"SearchSnippet/get": true,
	"Identity/get":      true, "Identity/changes": true,
	"EmailSubmission/get": true, "EmailSubmission/changes": true, "EmailSubmission/query": true,
	"EmailSubmission/queryChanges": true, "EmailSubmission/set": true,
}

// methodWithoutAccount is the one method that takes no accountId.
const methodWithoutAccount = "Core/echo"

// Limits bound one API request.
type Limits struct {
	// MaxRequestBytes bounds the request body.
	MaxRequestBytes int64
	// MaxMethodCalls bounds the method calls of one request.
	MaxMethodCalls int
}

// Defaults of Limits.
const (
	DefaultMaxRequestBytes = 256 << 10
	DefaultMaxMethodCalls  = 16
)

// WithDefaults replaces non-positive limits with the defaults.
func (l Limits) WithDefaults() Limits {
	if l.MaxRequestBytes <= 0 {
		l.MaxRequestBytes = DefaultMaxRequestBytes
	}
	if l.MaxMethodCalls <= 0 {
		l.MaxMethodCalls = DefaultMaxMethodCalls
	}
	return l
}

// RejectionKind says why a request was refused. It is a metric label, so the
// set is fixed.
type RejectionKind string

// The kinds of RejectionError.
const (
	RejectNotRequest        RejectionKind = "not_request"
	RejectTooLarge          RejectionKind = "too_large"
	RejectTooManyCalls      RejectionKind = "too_many_calls"
	RejectUnknownCapability RejectionKind = "unknown_capability"
	RejectUnknownMethod     RejectionKind = "unknown_method"
	RejectWrongAccount      RejectionKind = "wrong_account"
	RejectForeignSender     RejectionKind = "foreign_sender"
)

// RejectionError is why ValidateRequest refused a request. Detail names the
// problem without echoing request content beyond a method or capability name.
type RejectionError struct {
	Kind   RejectionKind
	Detail string
}

func (r *RejectionError) Error() string { return "webmail: " + string(r.Kind) + ": " + r.Detail }

func reject(kind RejectionKind, format string, args ...any) *RejectionError {
	return &RejectionError{Kind: kind, Detail: fmt.Sprintf(format, args...)}
}

// AsRejection returns err as a RejectionError when it is one.
func AsRejection(err error) (*RejectionError, bool) {
	var rejection *RejectionError
	ok := errors.As(err, &rejection)
	return rejection, ok
}

type apiRequest struct {
	Using       []string          `json:"using"`
	MethodCalls []json.RawMessage `json:"methodCalls"`
	CreatedIDs  json.RawMessage   `json:"createdIds,omitempty"`
}

// ValidateRequest checks a JMAP API request body for the mailbox whose
// Stalwart account is accountID and whose address is mailboxAddress, and
// returns the body to forward.
//
// The returned body is rebuilt from what was checked rather than the
// original bytes. A body with the same key twice ({"accountId":"mine",
// "accountId":"theirs"}) is read one way by Go and may be read the other by
// Stalwart; after the rebuild there is one key and one reading.
//
// A request is refused when it is not a JMAP request, is over the limits,
// uses a capability or method outside the allowed set, names any account but
// accountID (also as fromAccountId, which Email/copy takes), or submits an
// email with an envelope sender other than the mailbox itself. The last rule
// is only a guard: every message Stalwart submits is relayed to the Mail
// Core, which authorizes the sender again (docs/SMTP.md section 9).
func ValidateRequest(body []byte, accountID, mailboxAddress string, limits Limits) ([]byte, error) {
	limits = limits.WithDefaults()
	if int64(len(body)) > limits.MaxRequestBytes {
		return nil, reject(RejectTooLarge, "the request is larger than %d bytes", limits.MaxRequestBytes)
	}
	var request apiRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, reject(RejectNotRequest, "the body is not a JMAP request")
	}
	if len(request.MethodCalls) == 0 {
		return nil, reject(RejectNotRequest, "methodCalls is empty")
	}
	if len(request.MethodCalls) > limits.MaxMethodCalls {
		return nil, reject(RejectTooManyCalls, "at most %d method calls per request", limits.MaxMethodCalls)
	}
	for _, capability := range request.Using {
		if !allowedCapabilities[capability] {
			return nil, reject(RejectUnknownCapability, "capability %q is not available", capability)
		}
	}
	calls := make([][3]any, 0, len(request.MethodCalls))
	for _, raw := range request.MethodCalls {
		call, err := checkCall(raw, accountID, mailboxAddress)
		if err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	forward := map[string]any{"using": request.Using, "methodCalls": calls}
	if len(bytes.TrimSpace(request.CreatedIDs)) > 0 {
		forward["createdIds"] = request.CreatedIDs
	}
	rebuilt, err := json.Marshal(forward)
	if err != nil {
		return nil, reject(RejectNotRequest, "the request cannot be encoded")
	}
	return rebuilt, nil
}

// checkCall validates one [name, arguments, callId] triple and returns it
// with the arguments as a map, so duplicate keys are gone.
func checkCall(raw json.RawMessage, accountID, mailboxAddress string) ([3]any, error) {
	var triple []json.RawMessage
	if err := json.Unmarshal(raw, &triple); err != nil || len(triple) != 3 {
		return [3]any{}, reject(RejectNotRequest, "a method call is not [name, arguments, callId]")
	}
	var name, callID string
	var arguments map[string]json.RawMessage
	if json.Unmarshal(triple[0], &name) != nil || json.Unmarshal(triple[2], &callID) != nil ||
		json.Unmarshal(triple[1], &arguments) != nil || arguments == nil {
		return [3]any{}, reject(RejectNotRequest, "a method call is not [name, arguments, callId]")
	}
	if !allowedMethods[name] {
		return [3]any{}, reject(RejectUnknownMethod, "method %q is not available", name)
	}
	if name != methodWithoutAccount {
		if err := checkAccount(name, arguments, accountID); err != nil {
			return [3]any{}, err
		}
	}
	if name == "EmailSubmission/set" {
		if err := checkSubmissionEnvelopes(arguments, mailboxAddress); err != nil {
			return [3]any{}, err
		}
	}
	return [3]any{name, arguments, callID}, nil
}

// checkAccount requires accountId to be the mailbox's account, and
// fromAccountId, when given, too. A back-reference to an account ID
// ("#accountId") is refused: its value would be known only to Stalwart.
func checkAccount(method string, arguments map[string]json.RawMessage, accountID string) error {
	for _, key := range []string{"#accountId", "#fromAccountId"} {
		if _, found := arguments[key]; found {
			return reject(RejectWrongAccount, "%s: %s is not allowed", method, key)
		}
	}
	if !isAccount(arguments["accountId"], accountID) {
		return reject(RejectWrongAccount, "%s: accountId is not the mailbox's account", method)
	}
	if from, found := arguments["fromAccountId"]; found && !isAccount(from, accountID) {
		return reject(RejectWrongAccount, "%s: fromAccountId is not the mailbox's account", method)
	}
	return nil
}

func isAccount(raw json.RawMessage, accountID string) bool {
	var got string
	return json.Unmarshal(raw, &got) == nil && got != "" && got == accountID
}

// checkSubmissionEnvelopes refuses a created EmailSubmission whose envelope
// names a sender other than the mailbox, and rewrites the submissions and
// envelopes it read into arguments with one key each (see ValidateRequest). A
// submission without an envelope takes its sender from the message's
// headers, and the Mail Core checks that at relay time.
func checkSubmissionEnvelopes(arguments map[string]json.RawMessage, mailboxAddress string) error {
	rawCreate, found := arguments["create"]
	if !found || string(bytes.TrimSpace(rawCreate)) == "null" {
		return nil
	}
	create, ok := objectOf(rawCreate)
	if !ok {
		return reject(RejectNotRequest, "EmailSubmission/set: create is not an object")
	}
	for id, rawSubmission := range create {
		fields, ok := objectOf(rawSubmission)
		if !ok {
			return reject(RejectNotRequest, "EmailSubmission/set: a submission is not an object")
		}
		if rawEnvelope, found := fields["envelope"]; found && string(bytes.TrimSpace(rawEnvelope)) != "null" {
			envelope, err := checkEnvelope(rawEnvelope, mailboxAddress)
			if err != nil {
				return err
			}
			fields["envelope"] = envelope
		}
		create[id] = encodeObject(fields)
	}
	arguments["create"] = encodeObject(create)
	return nil
}

// checkEnvelope requires the envelope's mailFrom to be the mailbox and
// returns the envelope with one key each.
func checkEnvelope(raw json.RawMessage, mailboxAddress string) (json.RawMessage, error) {
	envelope, ok := objectOf(raw)
	if !ok {
		return nil, reject(RejectNotRequest, "EmailSubmission/set: envelope is not an object")
	}
	mailFrom, ok := objectOf(envelope["mailFrom"])
	if !ok {
		return nil, reject(RejectForeignSender, "EmailSubmission/set: the envelope sender must be the mailbox")
	}
	var email string
	if json.Unmarshal(mailFrom["email"], &email) != nil || !strings.EqualFold(strings.TrimSpace(email), mailboxAddress) {
		return nil, reject(RejectForeignSender, "EmailSubmission/set: the envelope sender must be the mailbox")
	}
	envelope["mailFrom"] = encodeObject(mailFrom)
	return encodeObject(envelope), nil
}

// objectOf decodes a JSON object into a map with one entry per key (the last
// of a repeated key, as encoding/json reads it); ok is false for anything
// else, including null.
func objectOf(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, false
	}
	return object, true
}

// encodeObject is the JSON of an object made of already valid values.
func encodeObject(object map[string]json.RawMessage) json.RawMessage {
	encoded, err := json.Marshal(object)
	if err != nil {
		return json.RawMessage("{}") // unreachable: every value was decoded from JSON
	}
	return encoded
}
