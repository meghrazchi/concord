package rpc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// mailboxProcedures are the only RPCs a mailbox app password may reach: the
// two calls concord-smtp makes for a mail client's session, and the malware
// scan that `concordctl mailbox import` asks for before it appends mail to
// the mailbox. App passwords exist for mail clients (IMAP and POP3 are
// checked by Stalwart itself), so
// the REST API, MCP, /v1/tools and every other RPC treat the token as an
// unknown key. The procedure is a fact the core knows about the surface that
// is calling it, which an adapter cannot misreport the way a header could,
// and it needs no extra secret to deploy. TestMailboxKindIsLimitedToSMTPSurface
// enumerates every procedure against this set.
var mailboxProcedures = map[string]bool{
	corev1connect.CredentialServiceAuthenticateMailboxProcedure: true,
	corev1connect.MessageServiceSubmitMessageProcedure:          true,
	corev1connect.MailScanServiceScanMessageProcedure:           true,
}

// authInterceptor authenticates every incoming RPC: the bearer key from the
// Authorization header is resolved by the Authenticator into a principal
// that is stored in the context (WithPrincipal). An OAuth access token is
// resolved by the AccessTokenAuthenticator instead, for the protected
// resource named in authn.ResourceHeader; without one (OAuth disabled)
// access tokens are refused. Requests without a valid key never reach a
// handler.
type authInterceptor struct {
	auth   Authenticator
	access AccessTokenAuthenticator
	// sessions and console resolve a console session that the console
	// adapter forwards (authn.SessionHeader); nil refuses sessions.
	sessions SessionAuthenticator
	console  ServiceAuthenticator
	// rules enforces the organization's IP allowlist on keys; nil skips it.
	rules AccessRuleSource
}

var _ connect.Interceptor = authInterceptor{}

// NewAuthInterceptor returns the authentication interceptor for unary and
// streaming handlers. Client-side calls pass through unchanged.
func NewAuthInterceptor(auth Authenticator) connect.Interceptor {
	return authInterceptor{auth: auth}
}

func (a authInterceptor) authenticate(ctx context.Context, procedure string, header http.Header) (context.Context, error) {
	token, err := authn.BearerToken(header)
	if err != nil {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	if _, forwarded := header[http.CanonicalHeaderKey(authn.SessionHeader)]; forwarded {
		return a.authenticateSession(ctx, procedure, token, header)
	}
	if strings.HasPrefix(token, authn.MailboxBearerPrefix) && !mailboxProcedures[procedure] {
		// Refused before any verification: the answer is the one for an
		// unknown key, so nothing says whether the password was right.
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	var principal model.Principal
	switch {
	case !authn.IsOAuthToken(token):
		principal, err = a.auth.Authenticate(ctx, token)
	case authn.IsOAuthAccessToken(token) && a.access != nil:
		principal, err = a.access.AuthenticateAccessToken(ctx, token, header.Get(authn.ResourceHeader))
	default: // refresh tokens and codes are never bearers; OAuth may be off
		err = model.ErrUnauthenticated
	}
	if err != nil {
		if errors.Is(err, model.ErrUnauthenticated) {
			return nil, ToConnect(model.ErrUnauthenticated)
		}
		return nil, ToConnect(err)
	}
	if principal.OrgID == "" || (principal.Kind == model.CredentialMailbox && !mailboxProcedures[procedure]) {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	if err := a.admitAddress(ctx, principal); err != nil {
		return nil, ToConnect(err)
	}
	return WithPrincipal(ctx, principal), nil
}

// admitAddress enforces the organization's IP allowlist on API, SMTP and MCP
// keys, after the key verified so that nobody else learns anything.
// Console sessions are checked by the identity use case; mailbox app
// passwords and OAuth access tokens are not covered (docs/API.md). Without
// a client address an allowlisted organization is refused.
func (a authInterceptor) admitAddress(ctx context.Context, principal model.Principal) error {
	if a.rules == nil || principal.Kind == model.CredentialMailbox || principal.GrantID != "" {
		return nil
	}
	rules, err := a.rules.AccessRules(ctx, principal.OrgID)
	if err != nil {
		return fmt.Errorf("access rules: %w", model.ErrUnavailable)
	}
	if !rules.AllowsAddress(clientip.From(ctx)) {
		return errAddressNotAllowed
	}
	return nil
}

var errAddressNotAllowed = &model.RejectionError{
	Reason:  reason.IPNotAllowed,
	Message: "this address is not in the organization's IP allowlist",
}

// authenticateSession resolves a console session forwarded by the console
// adapter. The bearer must be the console service token: the adapter has
// checked the console host, Origin and CSRF token, which the core cannot, so
// nobody else may present a session this way. The mailbox-only procedures
// never accept one.
func (a authInterceptor) authenticateSession(ctx context.Context, procedure, bearer string, header http.Header) (context.Context, error) {
	if a.sessions == nil || a.console == nil || mailboxProcedures[procedure] {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	if _, err := a.console.AuthenticateService(ctx, bearer); err != nil {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	principal, err := a.sessions.SessionPrincipal(ctx, header.Get(authn.SessionHeader), model.OrgID(header.Get(authn.OrgHeader)))
	if err != nil {
		return nil, ToConnect(err)
	}
	if principal.OrgID == "" {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	return WithPrincipal(ctx, principal), nil
}

// WrapUnary implements connect.Interceptor.
func (a authInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		ctx, err := a.authenticate(clientip.With(ctx, req.Header().Get(clientip.Header)), req.Spec().Procedure, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

// WrapStreamingClient implements connect.Interceptor (no-op).
func (authInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

// WrapStreamingHandler implements connect.Interceptor.
func (a authInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := a.authenticate(clientip.With(ctx, conn.RequestHeader().Get(clientip.Header)), conn.Spec().Procedure, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
