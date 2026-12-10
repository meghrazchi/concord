package webmail

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// JMAP capability URIs (RFC 8620, 8621, 9661) the proxy lets through.
const (
	CapabilityCore       = "urn:ietf:params:jmap:core"
	CapabilityMail       = "urn:ietf:params:jmap:mail"
	CapabilitySubmission = "urn:ietf:params:jmap:submission"
	CapabilitySieve      = "urn:ietf:params:jmap:sieve"
)

// allowedCapabilities are the only capabilities a request may use and the
// session advertises. Contacts, calendars and Stalwart's own extensions are
// not part of webmail yet.
var allowedCapabilities = map[string]bool{
	CapabilityCore: true, CapabilityMail: true, CapabilitySubmission: true, CapabilitySieve: true,
}

// methodRule says where a method may be called.
type methodRule int

const (
	// ruleRead reads mail: allowed on the mailbox's own account and on every
	// shared account.
	ruleRead methodRule = iota
	// ruleWrite changes the mail of an account: allowed on the own account
	// and on a shared account the mailbox may write.
	ruleWrite
	// ruleOwn is for what only the signed-in mailbox itself does: folders
	// (a shared mailbox's folders are its owner's), sending, identities and
	// filters. Never on a shared account.
	ruleOwn
)

// allowedMethods are the JMAP methods a request may call, with where each
// may be called. Identity/set is absent on purpose: identities come from
// the mailbox and its aliases, so a client cannot invent a sending identity.
// Email/copy is listed because the account check covers both its accounts.
var allowedMethods = map[string]methodRule{
	"Core/echo":   ruleRead,
	"Blob/get":    ruleRead,
	"Mailbox/get": ruleRead, "Mailbox/changes": ruleRead, "Mailbox/query": ruleRead, "Mailbox/queryChanges": ruleRead, "Mailbox/set": ruleOwn,
	"Thread/get": ruleRead, "Thread/changes": ruleRead,
	"Email/get": ruleRead, "Email/changes": ruleRead, "Email/query": ruleRead, "Email/queryChanges": ruleRead, "Email/parse": ruleRead,
	"Email/set": ruleWrite, "Email/copy": ruleWrite, "Email/import": ruleWrite,
	"SearchSnippet/get": ruleRead,
	"Identity/get":      ruleOwn, "Identity/changes": ruleOwn,
	"EmailSubmission/get": ruleOwn, "EmailSubmission/changes": ruleOwn, "EmailSubmission/query": ruleOwn,
	"EmailSubmission/queryChanges": ruleOwn, "EmailSubmission/set": ruleOwn,
	"SieveScript/get": ruleOwn, "SieveScript/changes": ruleOwn, "SieveScript/query": ruleOwn,
	"SieveScript/queryChanges": ruleOwn, "SieveScript/set": ruleOwn, "SieveScript/validate": ruleOwn,
}

// Method names the proxy treats specially.
const (
	methodWithoutAccount = "Core/echo" // takes no accountId
	methodSieveSet       = "SieveScript/set"
	methodSubmissionSet  = "EmailSubmission/set"
)

// Access is the accounts a signed-in mailbox may name in a request: its own
// and the shared ones the Mail Core granted. The proxy never decides it; it
// is read from the core's answer at sign-in.
type Access struct {
	// AccountID is the mailbox's own account.
	AccountID string
	// Shared are the accounts of the shared mailboxes the mailbox may open,
	// by JMAP account ID; the value reports whether it may change mail.
	Shared map[string]bool
}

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
	RejectReadOnlyAccount   RejectionKind = "read_only_account"
	RejectOwnAccountOnly    RejectionKind = "own_account_only"
	RejectForeignSender     RejectionKind = "foreign_sender"
	RejectSieveScript       RejectionKind = "sieve_script"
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

// Checked is a request ValidateRequest accepted.
type Checked struct {
	// Body is the request to forward, rebuilt from what was checked.
	Body []byte
	// SieveBlobIDs are the blobs the request stores as Sieve scripts
	// (SieveScript/set). Their content is not in the request, so the caller
	// must fetch each and pass it to ValidateSieve before forwarding Body.
	SieveBlobIDs []string
	// SieveCreates is the number of scripts the request creates; the caller
	// checks it against MaxSieveScripts.
	SieveCreates int
}

// ValidateRequest checks a JMAP API request body for the mailbox whose
// accounts are access and whose address is mailboxAddress.
//
// The returned body is rebuilt from what was checked rather than the
// original bytes. A body with the same key twice ({"accountId":"mine",
// "accountId":"theirs"}) is read one way by Go and may be read the other by
// Stalwart; after the rebuild there is one key and one reading.
//
// A request is refused when it is not a JMAP request, is over the limits,
// uses a capability or method outside the allowed set, names an account the
// mailbox may not open (also as fromAccountId, which Email/copy takes), calls
// a method on a shared account that the rights of the grant or the method do
// not allow (a read-only grant never changes mail; folders, sending,
// identities and Sieve scripts are the mailbox's own), or submits an email
// with an envelope sender other than the mailbox itself. The last rule is
// only a guard: every message Stalwart submits is relayed to the Mail Core,
// which authorizes the sender again (docs/SMTP.md section 9).
func ValidateRequest(body []byte, access Access, mailboxAddress string, limits Limits) (Checked, error) {
	limits = limits.WithDefaults()
	if int64(len(body)) > limits.MaxRequestBytes {
		return Checked{}, reject(RejectTooLarge, "the request is larger than %d bytes", limits.MaxRequestBytes)
	}
	var request apiRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return Checked{}, reject(RejectNotRequest, "the body is not a JMAP request")
	}
	if len(request.MethodCalls) == 0 {
		return Checked{}, reject(RejectNotRequest, "methodCalls is empty")
	}
	if len(request.MethodCalls) > limits.MaxMethodCalls {
		return Checked{}, reject(RejectTooManyCalls, "at most %d method calls per request", limits.MaxMethodCalls)
	}
	for _, capability := range request.Using {
		if !allowedCapabilities[capability] {
			return Checked{}, reject(RejectUnknownCapability, "capability %q is not available", capability)
		}
	}
	var checked Checked
	calls := make([][3]any, 0, len(request.MethodCalls))
	for _, raw := range request.MethodCalls {
		call, err := checkCall(raw, access, mailboxAddress, &checked)
		if err != nil {
			return Checked{}, err
		}
		calls = append(calls, call)
	}
	forward := map[string]any{"using": request.Using, "methodCalls": calls}
	if len(bytes.TrimSpace(request.CreatedIDs)) > 0 {
		forward["createdIds"] = request.CreatedIDs
	}
	rebuilt, err := json.Marshal(forward)
	if err != nil {
		return Checked{}, reject(RejectNotRequest, "the request cannot be encoded")
	}
	checked.Body = rebuilt
	return checked, nil
}

// checkCall validates one [name, arguments, callId] triple and returns it
// with the arguments as a map, so duplicate keys are gone.
func checkCall(raw json.RawMessage, access Access, mailboxAddress string, checked *Checked) ([3]any, error) {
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
	rule, allowed := allowedMethods[name]
	if !allowed {
		return [3]any{}, reject(RejectUnknownMethod, "method %q is not available", name)
	}
	if name != methodWithoutAccount {
		if err := checkAccount(name, rule, arguments, access); err != nil {
			return [3]any{}, err
		}
	}
	switch name {
	case methodSubmissionSet:
		if err := checkSubmissionEnvelopes(arguments, mailboxAddress); err != nil {
			return [3]any{}, err
		}
	case methodSieveSet:
		if err := checkSieveSet(arguments, checked); err != nil {
			return [3]any{}, err
		}
	}
	return [3]any{name, arguments, callID}, nil
}

// checkAccount requires accountId to be an account the mailbox may call the
// method on, and fromAccountId, when given, one it may read. A back-reference
// to an account ID ("#accountId") is refused: its value would be known only
// to Stalwart.
func checkAccount(method string, rule methodRule, arguments map[string]json.RawMessage, access Access) error {
	for _, key := range []string{"#accountId", "#fromAccountId"} {
		if _, found := arguments[key]; found {
			return reject(RejectWrongAccount, "%s: %s is not allowed", method, key)
		}
	}
	accountID, ok := accountOf(arguments["accountId"])
	if !ok {
		return reject(RejectWrongAccount, "%s: accountId is not an account of the mailbox", method)
	}
	if err := access.permit(method, rule, accountID); err != nil {
		return err
	}
	if from, found := arguments["fromAccountId"]; found {
		fromID, ok := accountOf(from)
		if !ok {
			return reject(RejectWrongAccount, "%s: fromAccountId is not an account of the mailbox", method)
		}
		if err := access.permit(method, ruleRead, fromID); err != nil {
			return err
		}
	}
	return nil
}

// permit reports whether method, which follows rule, may be called on the
// account.
func (a Access) permit(method string, rule methodRule, accountID string) error {
	if accountID == a.AccountID {
		return nil
	}
	write, shared := a.Shared[accountID]
	switch {
	case !shared:
		return reject(RejectWrongAccount, "%s: the account is not an account of the mailbox", method)
	case rule == ruleOwn:
		return reject(RejectOwnAccountOnly, "%s is not available on a shared mailbox", method)
	case rule == ruleWrite && !write:
		return reject(RejectReadOnlyAccount, "%s: the shared mailbox is read only", method)
	}
	return nil
}

// accountOf decodes an account ID; ok is false for anything but a non-empty
// string.
func accountOf(raw json.RawMessage) (string, bool) {
	var id string
	if json.Unmarshal(raw, &id) != nil || id == "" {
		return "", false
	}
	return id, true
}

// checkSieveSet checks a SieveScript/set call and rewrites its create and
// update objects with one key each. The script text is not in the request:
// it is a blob uploaded earlier, which the caller fetches and validates
// (Checked.SieveBlobIDs) before the request is forwarded. So a blob ID must
// be a plain ID (never a reference to a result of another call), and no key
// may be read two ways.
func checkSieveSet(arguments map[string]json.RawMessage, checked *Checked) error {
	for _, key := range []string{"#create", "#update"} {
		if _, found := arguments[key]; found {
			return reject(RejectSieveScript, "SieveScript/set: %s is not allowed", key)
		}
	}
	for _, key := range []string{"create", "update"} {
		rawObjects, found := arguments[key]
		if !found || string(bytes.TrimSpace(rawObjects)) == "null" {
			continue
		}
		rebuilt, err := checkSieveObjects(key, rawObjects, checked)
		if err != nil {
			return err
		}
		arguments[key] = rebuilt
	}
	return nil
}

// checkSieveObjects checks the create or update map of a SieveScript/set,
// collects the blobs it stores and returns it with one key per property.
func checkSieveObjects(key string, rawObjects json.RawMessage, checked *Checked) (json.RawMessage, error) {
	objects, ok := objectOf(rawObjects)
	if !ok {
		return nil, reject(RejectNotRequest, "SieveScript/set: %s is not an object", key)
	}
	if key == "create" {
		if len(objects) > MaxSieveCreatesPerRequest {
			return nil, reject(RejectSieveScript, "at most %d scripts are created per request", MaxSieveCreatesPerRequest)
		}
		checked.SieveCreates += len(objects)
	}
	for id, rawObject := range objects {
		fields, ok := objectOf(rawObject)
		if !ok {
			return nil, reject(RejectNotRequest, "SieveScript/set: a script is not an object")
		}
		blobID, err := sieveBlobID(fields)
		if err != nil {
			return nil, err
		}
		if blobID != "" {
			checked.SieveBlobIDs = append(checked.SieveBlobIDs, blobID)
		}
		objects[id] = encodeObject(fields)
	}
	return encodeObject(objects), nil
}

// sieveBlobID returns the blob ID a script object stores, "" when it has
// none, and refuses a property that could name one another way.
func sieveBlobID(fields map[string]json.RawMessage) (string, error) {
	for key := range fields {
		if strings.HasPrefix(key, "#") || (key != "blobId" && strings.HasPrefix(key, "blobId")) {
			return "", reject(RejectSieveScript, "SieveScript/set: the property %q is not allowed", printable(key))
		}
	}
	raw, found := fields["blobId"]
	if !found {
		return "", nil
	}
	var blobID string
	if json.Unmarshal(raw, &blobID) != nil || !ValidBlobID(blobID) {
		return "", reject(RejectSieveScript, "SieveScript/set: blobId must be the ID of an uploaded script")
	}
	return blobID, nil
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
