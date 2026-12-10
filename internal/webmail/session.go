package webmail

import (
	"encoding/json"
	"errors"
	"fmt"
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

// Session is what the proxy takes from Stalwart's session resource.
type Session struct {
	// AccountID is the mailbox's primary mail account.
	AccountID string
	// APIURL and DownloadURL are the URLs Stalwart advertised, to be reduced
	// to a path and joined to the configured Stalwart address (the master
	// credentials must only ever reach that host).
	APIURL, DownloadURL string
	// Body is the session resource the client gets: only the mailbox's
	// account, only the allowed capabilities, and the proxy's URLs.
	Body []byte
}

// RewriteSession turns Stalwart's session resource of the mailbox into the
// one the webmail client gets. publicBase is the proxy's public URL below
// which SessionPath, APIPath and the others are served, without a trailing
// slash (https://api.example.com/jmap).
//
// Only the mailbox's own account is kept: shared and group accounts Stalwart
// lists are hidden until shared mailboxes are built. The URLs point at the
// proxy, so the client never learns Stalwart's address, and the limits of the
// core capability are lowered to the proxy's.
func RewriteSession(upstream []byte, mailboxAddress, publicBase string, limits Limits) (Session, error) {
	limits = limits.WithDefaults()
	var fields map[string]json.RawMessage
	if json.Unmarshal(upstream, &fields) != nil {
		return Session{}, ErrNoMailAccount
	}
	primary := decodeOrZero[map[string]string](fields["primaryAccounts"])
	session := Session{
		AccountID: primary[CapabilityMail],
		APIURL:    decodeOrZero[string](fields["apiUrl"]), DownloadURL: decodeOrZero[string](fields["downloadUrl"]),
	}
	if session.AccountID == "" || session.APIURL == "" || session.DownloadURL == "" {
		return Session{}, ErrNoMailAccount
	}
	capabilities, err := rewriteCapabilities(fields["capabilities"], limits)
	if err != nil {
		return Session{}, err
	}
	account, err := rewriteAccount(fields["accounts"], session.AccountID)
	if err != nil {
		return Session{}, err
	}
	primaryAccounts := map[string]string{}
	for capability, id := range primary {
		if id == session.AccountID && allowedCapabilities[capability] {
			primaryAccounts[capability] = id
		}
	}
	out := map[string]any{
		"capabilities":    capabilities,
		"accounts":        map[string]json.RawMessage{session.AccountID: account},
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

// rewriteAccount returns the account with the allowed capabilities only.
func rewriteAccount(raw json.RawMessage, accountID string) (json.RawMessage, error) {
	accounts, ok := objectOf(raw)
	if !ok {
		return nil, ErrNoMailAccount
	}
	account, ok := objectOf(accounts[accountID])
	if !ok {
		return nil, ErrNoMailAccount
	}
	capabilities := map[string]json.RawMessage{}
	if all, ok := objectOf(account["accountCapabilities"]); ok {
		for capability, value := range all {
			if allowedCapabilities[capability] {
				capabilities[capability] = value
			}
		}
	}
	account["accountCapabilities"] = encodeObject(capabilities)
	return encodeObject(account), nil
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
