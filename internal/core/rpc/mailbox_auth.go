package rpc

import (
	"context"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// AppPasswordVerifier authenticates a mailbox address and an app password
// (implemented by *inbox.Service).
type AppPasswordVerifier interface {
	AuthenticateAppPassword(ctx context.Context, address, secret string) (model.Principal, error)
}

// mailboxAuthenticator extends an Authenticator with the bearer tokens of
// mail-client sessions (authn.MailboxBearerPrefix).
type mailboxAuthenticator struct {
	next      Authenticator
	passwords AppPasswordVerifier
}

// NewMailboxAuthenticator returns an Authenticator that resolves mailbox
// bearer tokens ("concord_mbx_<app password>_<address>", sent by
// concord-smtp for a session a mail client authenticated with an app
// password) through passwords, and every other token through next.
func NewMailboxAuthenticator(next Authenticator, passwords AppPasswordVerifier) Authenticator {
	return mailboxAuthenticator{next: next, passwords: passwords}
}

// Authenticate implements Authenticator.
func (a mailboxAuthenticator) Authenticate(ctx context.Context, secret string) (model.Principal, error) {
	if address, appPassword, ok := authn.ParseMailboxBearer(secret); ok {
		return a.passwords.AuthenticateAppPassword(ctx, address, appPassword) //nolint:wrapcheck // the use case's errors are returned unchanged
	}
	if strings.HasPrefix(secret, authn.MailboxBearerPrefix) {
		return model.Principal{}, model.ErrUnauthenticated // a malformed mailbox token
	}
	return a.next.Authenticate(ctx, secret) //nolint:wrapcheck // the key authenticator's errors are returned unchanged
}
