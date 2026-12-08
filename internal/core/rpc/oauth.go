package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/oauth"
)

// OAuthUseCases is what the OAuthService handler needs (implemented by
// *oauth.Service).
type OAuthUseCases interface {
	RegisterClient(ctx context.Context, c identity.Client, in oauth.Registration) (model.OAuthClient, error)
	StartAuthorization(ctx context.Context, c identity.Client, sessionToken string, req oauth.AuthorizationRequest) (oauth.Consent, error)
	Authorize(ctx context.Context, c identity.Client, sessionToken string, d oauth.Decision) (string, error)
	Token(ctx context.Context, c identity.Client, req oauth.TokenRequest) (oauth.Tokens, error)
	Revoke(ctx context.Context, c identity.Client, clientID, token string) error
	ListGrants(ctx context.Context, sessionToken string) ([]model.OAuthGrant, error)
	RevokeGrant(ctx context.Context, c identity.Client, sessionToken, rawID string) error
}

var _ OAuthUseCases = (*oauth.Service)(nil)

// OAuthHandler implements corev1connect.OAuthServiceHandler. Like the
// IdentityService it is mounted behind the service interceptor with the
// console's token, and admits only the console principal.
type OAuthHandler struct {
	uc  OAuthUseCases
	log *slog.Logger
}

var _ corev1connect.OAuthServiceHandler = (*OAuthHandler)(nil)

// NewOAuthHandler returns the OAuthService handler (log may be nil).
func NewOAuthHandler(uc OAuthUseCases, log *slog.Logger) *OAuthHandler {
	return &OAuthHandler{uc: uc, log: orDiscard(log)}
}

func (h *OAuthHandler) guard(ctx context.Context, proc string) error {
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != ConsoleService {
		err = model.ErrPermissionDenied
	}
	if err != nil {
		return identFail(ctx, h.log, proc, err)
	}
	return nil
}

func oauthClient(c *model.OAuthClient) *corev1.OAuthClient {
	return &corev1.OAuthClient{
		Id: string(c.ID), Name: c.Name, RedirectUris: append([]string(nil), c.RedirectURIs...), CreateTime: identTimestamp(c.CreatedAt),
	}
}

func oauthGrant(g *model.OAuthGrant) *corev1.OAuthGrant {
	return &corev1.OAuthGrant{
		Id: string(g.ID), OrgId: string(g.OrgID), UserId: string(g.UserID), ClientId: string(g.ClientID),
		ClientName: g.ClientName, Scopes: identScopes(g.Scopes), Resource: g.Resource,
		CreateTime: identTimestamp(g.CreatedAt), ExpireTime: identTimestamp(g.ExpiresAt), LastUseTime: identTimestamp(g.LastUsedAt),
	}
}

func oauthRequest(r *corev1.AuthorizationRequest) oauth.AuthorizationRequest {
	return oauth.AuthorizationRequest{
		ClientID: r.GetClientId(), RedirectURI: r.GetRedirectUri(), ResponseType: r.GetResponseType(),
		CodeChallenge: r.GetCodeChallenge(), CodeChallengeMethod: r.GetCodeChallengeMethod(),
		Scope: r.GetScope(), Resource: r.GetResource(),
	}
}

// RegisterClient registers a public client.
func (h *OAuthHandler) RegisterClient(ctx context.Context, req *connect.Request[corev1.RegisterClientRequest]) (*connect.Response[corev1.RegisterClientResponse], error) {
	const proc = corev1connect.OAuthServiceRegisterClientProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	c, err := h.uc.RegisterClient(ctx, consoleClient(m.GetClient()), oauth.Registration{
		ClientName: m.GetClientName(), RedirectURIs: m.GetRedirectUris(), GrantTypes: m.GetGrantTypes(),
		ResponseTypes: m.GetResponseTypes(), TokenEndpointAuthMethod: m.GetTokenEndpointAuthMethod(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RegisterClientResponse{Client: oauthClient(&c)}), nil
}

// StartAuthorization validates an authorization request.
func (h *OAuthHandler) StartAuthorization(ctx context.Context, req *connect.Request[corev1.StartAuthorizationRequest]) (*connect.Response[corev1.StartAuthorizationResponse], error) {
	const proc = corev1connect.OAuthServiceStartAuthorizationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	c, err := h.uc.StartAuthorization(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), oauthRequest(m.GetRequest()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.StartAuthorizationResponse{
		Client: oauthClient(&c.Client), RedirectUri: c.RedirectURI, Resource: c.Resource,
		Scopes: identScopes(c.Scopes), UserEmail: c.User.Email,
	}
	for _, o := range c.Orgs {
		out.Organizations = append(out.Organizations, &corev1.ConsentOrganization{
			OrgId: string(o.OrgID), Name: o.Name, Role: string(o.Role), GrantableScopes: identScopes(o.Grantable),
		})
	}
	return connect.NewResponse(out), nil
}

// Authorize records consent and returns a code.
func (h *OAuthHandler) Authorize(ctx context.Context, req *connect.Request[corev1.AuthorizeRequest]) (*connect.Response[corev1.AuthorizeResponse], error) {
	const proc = corev1connect.OAuthServiceAuthorizeProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	r := oauthRequest(m.GetRequest())
	code, err := h.uc.Authorize(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), oauth.Decision{
		Request: r, OrgID: m.GetOrgId(), Scopes: m.GetScopes(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.AuthorizeResponse{Code: code, RedirectUri: r.RedirectURI}), nil
}

// ExchangeToken runs the token endpoint.
func (h *OAuthHandler) ExchangeToken(ctx context.Context, req *connect.Request[corev1.ExchangeTokenRequest]) (*connect.Response[corev1.ExchangeTokenResponse], error) {
	const proc = corev1connect.OAuthServiceExchangeTokenProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	t, err := h.uc.Token(ctx, consoleClient(m.GetClient()), oauth.TokenRequest{
		GrantType: m.GetGrantType(), ClientID: m.GetClientId(), Code: m.GetCode(), RedirectURI: m.GetRedirectUri(),
		CodeVerifier: m.GetCodeVerifier(), RefreshToken: m.GetRefreshToken(), Scope: m.GetScope(), Resource: m.GetResource(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ExchangeTokenResponse{
		AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, ExpiresInSeconds: int64(t.ExpiresIn.Seconds()),
		Scopes: identScopes(t.Scopes), Resource: t.Resource,
	}), nil
}

// RevokeToken revokes a token (RFC 7009).
func (h *OAuthHandler) RevokeToken(ctx context.Context, req *connect.Request[corev1.RevokeTokenRequest]) (*connect.Response[corev1.RevokeTokenResponse], error) {
	const proc = corev1connect.OAuthServiceRevokeTokenProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.Revoke(ctx, consoleClient(m.GetClient()), m.GetClientId(), m.GetToken()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RevokeTokenResponse{}), nil
}

// ListGrants lists the caller's consents.
func (h *OAuthHandler) ListGrants(ctx context.Context, req *connect.Request[corev1.ListGrantsRequest]) (*connect.Response[corev1.ListGrantsResponse], error) {
	const proc = corev1connect.OAuthServiceListGrantsProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	gs, err := h.uc.ListGrants(ctx, req.Msg.GetSessionToken())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.ListGrantsResponse{Grants: make([]*corev1.OAuthGrant, 0, len(gs))}
	for i := range gs {
		out.Grants = append(out.Grants, oauthGrant(&gs[i]))
	}
	return connect.NewResponse(out), nil
}

// RevokeGrant revokes one of the caller's consents.
func (h *OAuthHandler) RevokeGrant(ctx context.Context, req *connect.Request[corev1.RevokeGrantRequest]) (*connect.Response[corev1.RevokeGrantResponse], error) {
	const proc = corev1connect.OAuthServiceRevokeGrantProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.RevokeGrant(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetGrantId()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RevokeGrantResponse{}), nil
}
