package webmail

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ErrNoMailAccount means Stalwart's session has no mail account (the
// mailbox does not exist there yet, or the answer is not a JMAP session).
var ErrNoMailAccount = errors.New("webmail: the session has no mail account")

// Paths of the proxy below its public base URL.
const (
	SessionPath     = "/session"
	APIPath         = "/api"
	DownloadPath    = "/download"
	UploadPath      = "/upload"
	EventSourcePath = "/eventsource"
)

// SharedAccount is a shared mailbox the Mail Core granted the signed-in
// mailbox, as the core named it at sign-in.
type SharedAccount struct {
	// Address is the shared mailbox's address, which is also the name of its
	// account in Stalwart.
	Address string
	// Write reports whether the grant lets the mailbox change mail; false is
	// read only.
	Write bool
}

// Session is what the proxy takes from Stalwart's session resource.
type Session struct {
	// AccountID is the mailbox's primary mail account.
	AccountID string
	// Shared are the shared accounts the client may open, by JMAP account
	// ID, with whether each may be written: Stalwart lists them and the
	// Mail Core granted them.
	Shared map[string]bool
	// APIURL, DownloadURL and UploadURL are the URLs Stalwart advertised, to
	// be reduced to a path and joined to the configured Stalwart address
	// (the master credentials must only ever reach that host).
	APIURL, DownloadURL, UploadURL string
	// Body is the session resource the client gets: only the mailbox's
	// account, only the allowed capabilities, and the proxy's URLs.
	Body []byte
}

// Access returns the accounts a request of this session may name.
func (s Session) Access() Access { return Access{AccountID: s.AccountID, Shared: s.Shared} }

// Fingerprint identifies a set of shared accounts, so a cached session is
// reused only while the Mail Core still names the same ones with the same
// rights.
func Fingerprint(shared []SharedAccount) string {
	parts := make([]string, len(shared))
	for i, account := range shared {
		parts[i] = strings.ToLower(account.Address) + "=" + strconv.FormatBool(account.Write)
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// RewriteSession turns Stalwart's session resource of the mailbox into the
// one the webmail client gets. publicBase is the proxy's public URL below
// which SessionPath, APIPath and the others are served, without a trailing
// slash (https://api.example.com/jmap).
//
// Only the mailbox's own account and the shared accounts the Mail Core named
// are kept: another account Stalwart lists (a group, a mailbox shared by hand
// on the server) is hidden, and a granted account Stalwart does not list is
// not invented. A shared account is advertised read only when the grant is,
// with the mail capability alone. The URLs point at the proxy, so the client
// never learns Stalwart's address, the limits of the core capability are
// lowered to the proxy's, and the Sieve capability (own account only) is
// narrowed to the scripts the proxy lets through.
func RewriteSession(upstream []byte, mailboxAddress, publicBase string, limits Limits, shared []SharedAccount) (Session, error) {
	limits = limits.WithDefaults()
	var fields map[string]json.RawMessage
	if json.Unmarshal(upstream, &fields) != nil {
		return Session{}, ErrNoMailAccount
	}
	primary := decodeOrZero[map[string]string](fields["primaryAccounts"])
	session := Session{
		AccountID: primary[CapabilityMail],
		APIURL:    decodeOrZero[string](fields["apiUrl"]), DownloadURL: decodeOrZero[string](fields["downloadUrl"]),
		UploadURL: decodeOrZero[string](fields["uploadUrl"]),
	}
	if session.AccountID == "" || session.APIURL == "" || session.DownloadURL == "" {
		return Session{}, ErrNoMailAccount
	}
	capabilities, err := rewriteCapabilities(fields["capabilities"], limits)
	if err != nil {
		return Session{}, err
	}
	accounts, sharedIDs, err := rewriteAccounts(fields["accounts"], session.AccountID, shared)
	if err != nil {
		return Session{}, err
	}
	session.Shared = sharedIDs
	primaryAccounts := map[string]string{}
	for capability, id := range primary {
		if id == session.AccountID && allowedCapabilities[capability] {
			primaryAccounts[capability] = id
		}
	}
	out := map[string]any{
		"capabilities":    capabilities,
		"accounts":        accounts,
		"primaryAccounts": primaryAccounts,
		"username":        mailboxAddress,
		"apiUrl":          publicBase + APIPath,
		"downloadUrl":     publicBase + DownloadPath + "/{accountId}/{blobId}/{name}?accept={type}",
		"uploadUrl":       publicBase + UploadPath + "/{accountId}",
		"eventSourceUrl":  publicBase + EventSourcePath + "?types={types}&closeafter={closeafter}&ping={ping}",
	}
	if state, found := fields["state"]; found {
		out["state"] = state
	}
	if session.Body, err = json.Marshal(out); err != nil {
		return Session{}, fmt.Errorf("webmail: encoding the session: %w", err)
	}
	return session, nil
}

// rewriteCapabilities keeps the allowed capabilities and lowers the limits of
// the core capability to the proxy's.
func rewriteCapabilities(raw json.RawMessage, limits Limits) (map[string]json.RawMessage, error) {
	var capabilities map[string]json.RawMessage
	if json.Unmarshal(raw, &capabilities) != nil {
		return nil, ErrNoMailAccount
	}
	kept := map[string]json.RawMessage{}
	for capability, value := range capabilities {
		if allowedCapabilities[capability] {
			kept[capability] = value
		}
	}
	core, ok := objectOf(kept[CapabilityCore])
	if !ok {
		return nil, ErrNoMailAccount
	}
	lowerLimit(core, "maxSizeRequest", limits.MaxRequestBytes)
	lowerLimit(core, "maxCallsInRequest", int64(limits.MaxMethodCalls))
	kept[CapabilityCore] = encodeObject(core)
	return kept, nil
}

// decodeOrZero decodes raw as a T; anything that is not one (including a
// missing member) is the zero value, which the callers treat as absent.
func decodeOrZero[T any](raw json.RawMessage) T {
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		var zero T
		return zero
	}
	return value
}

// lowerLimit sets the numeric member key to ceiling unless it is lower
// already.
func lowerLimit(object map[string]json.RawMessage, key string, ceiling int64) {
	var current int64
	if json.Unmarshal(object[key], &current) == nil && current > 0 && current <= ceiling {
		return
	}
	object[key] = json.RawMessage(strconv.FormatInt(ceiling, 10))
}

// rewriteAccounts returns the accounts of the session the client gets and the
// IDs of its shared ones with their write flag. The own account keeps the
// allowed capabilities; a shared account (one Stalwart lists under the name
// of an address the core granted) keeps the mail capability only and is read
// only unless the grant writes.
func rewriteAccounts(raw json.RawMessage, accountID string, shared []SharedAccount) (map[string]json.RawMessage, map[string]bool, error) {
	upstream, ok := objectOf(raw)
	if !ok {
		return nil, nil, ErrNoMailAccount
	}
	own, ok := objectOf(upstream[accountID])
	if !ok {
		return nil, nil, ErrNoMailAccount
	}
	own["accountCapabilities"] = encodeObject(ownCapabilities(own["accountCapabilities"]))
	accounts := map[string]json.RawMessage{accountID: encodeObject(own)}
	sharedIDs := map[string]bool{}
	granted := make(map[string]bool, len(shared))
	for _, account := range shared {
		granted[strings.ToLower(account.Address)] = account.Write
	}
	for id, rawAccount := range upstream {
		account, ok := objectOf(rawAccount)
		if id == accountID || !ok {
			continue
		}
		write, isGranted := granted[strings.ToLower(decodeOrZero[string](account["name"]))]
		if !isGranted {
			continue
		}
		capabilities := map[string]json.RawMessage{}
		if all, ok := objectOf(account["accountCapabilities"]); ok && all[CapabilityMail] != nil {
			capabilities[CapabilityMail] = all[CapabilityMail]
		}
		account["accountCapabilities"] = encodeObject(capabilities)
		account["isPersonal"] = json.RawMessage("false")
		if !write || decodeOrZero[bool](account["isReadOnly"]) {
			account["isReadOnly"], write = json.RawMessage("true"), false
		}
		accounts[id], sharedIDs[id] = encodeObject(account), write
	}
	return accounts, sharedIDs, nil
}

// ownCapabilities keeps the allowed capabilities of the mailbox's own
// account and narrows Sieve to what the proxy lets through.
func ownCapabilities(raw json.RawMessage) map[string]json.RawMessage {
	capabilities := map[string]json.RawMessage{}
	all, ok := objectOf(raw)
	if !ok {
		return capabilities
	}
	for capability, value := range all {
		if allowedCapabilities[capability] {
			capabilities[capability] = value
		}
	}
	if sieve, found := capabilities[CapabilitySieve]; found {
		capabilities[CapabilitySieve] = narrowSieve(sieve)
	}
	return capabilities
}

// narrowSieve lowers the Sieve capability of an account to what ValidateSieve
// and the request checks allow, so a client offers no more than will work:
// no redirects, no notifications, no external lists, the allowed extensions
// and the proxy's size and count limits.
func narrowSieve(raw json.RawMessage) json.RawMessage {
	sieve, ok := objectOf(raw)
	if !ok {
		sieve = map[string]json.RawMessage{}
	}
	lowerLimit(sieve, "maxSizeScript", MaxSieveScriptBytes)
	lowerLimit(sieve, "maxNumberScripts", MaxSieveScripts)
	sieve["maxNumberRedirects"] = json.RawMessage("0")
	sieve["notificationMethods"] = json.RawMessage("[]")
	delete(sieve, "externalLists")
	extensions := make([]string, 0, len(allowedSieveExtensions))
	for extension := range allowedSieveExtensions {
		extensions = append(extensions, extension)
	}
	slices.Sort(extensions)
	if encoded, err := json.Marshal(extensions); err == nil {
		sieve["sieveExtensions"] = encoded
	}
	return encodeObject(sieve)
}

// ValidBlobID reports whether s can be a JMAP blob ID: the characters of the
// "Id" type of RFC 8620 section 1.2 (letters, digits, hyphen and underscore),
// at most 255.
func ValidBlobID(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// SafeFileName reduces a download name to one a response header can carry:
// printable ASCII without path separators, quotes or semicolons, at most 128
// characters, "download" when nothing is left.
func SafeFileName(name string) string {
	var out strings.Builder
	for i := range len(name) {
		c := name[i]
		if c < 0x20 || c > 0x7e || strings.IndexByte(`/\\";%`, c) >= 0 {
			c = '_'
		}
		out.WriteByte(c)
		if out.Len() == 128 {
			break
		}
	}
	if strings.Trim(out.String(), "._ ") == "" {
		return "download"
	}
	return out.String()
}
