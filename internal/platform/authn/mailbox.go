package authn

import "strings"

// MailboxBearerPrefix starts the bearer token concord-smtp forwards to the
// Mail Core for a session a mail client opened with a mailbox address and an
// app password:
//
//	concord_mbx_<app password>_<mailbox address>
//
// An app password is lower-case base32 (a-z, 2-7), so it never contains the
// separator, and the address is everything after it. The token carries the
// same secret the client typed; the core verifies it like any presented
// secret and caches only successes.
const MailboxBearerPrefix = "concord_mbx_"

// MailboxBearer builds the bearer token of a mailbox session.
func MailboxBearer(address, appPassword string) string {
	return MailboxBearerPrefix + appPassword + "_" + address
}

// ParseMailboxBearer splits a mailbox bearer token. ok is false when token
// is not one (the shape of the parts is checked by the core).
func ParseMailboxBearer(token string) (address, appPassword string, ok bool) {
	rest, found := strings.CutPrefix(token, MailboxBearerPrefix)
	if !found {
		return "", "", false
	}
	appPassword, address, found = strings.Cut(rest, "_")
	if !found || appPassword == "" || address == "" {
		return "", "", false
	}
	return address, appPassword, true
}
