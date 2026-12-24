package rpc

import (
	"context"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
)

// consoleSSOConfig never carries the client secret.
func consoleSSOConfig(config *model.SSOConfig) *corev1.SSOConfig {
	if config.OrgID == "" {
		return nil
	}
	return &corev1.SSOConfig{
		OrgId: string(config.OrgID), Issuer: config.Issuer, ClientId: config.ClientID, EmailDomain: config.EmailDomain,
		DefaultRole: string(config.DefaultRole), Enabled: config.Enabled, TrustIdpMfa: config.TrustIDPMFA,
		UpdateTime: identTimestamp(config.UpdatedAt),
	}
}

// GetSSOConfig implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) GetSSOConfig(ctx context.Context, req *connect.Request[corev1.GetSSOConfigRequest]) (*connect.Response[corev1.GetSSOConfigResponse], error) {
	const proc = corev1connect.IdentityServiceGetSSOConfigProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	config, err := h.uc.SSOConfig(ctx, req.Msg.GetSessionToken(), model.OrgID(req.Msg.GetOrgId()))
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.GetSSOConfigResponse{Config: consoleSSOConfig(&config), RedirectUri: h.uc.SSORedirectURL()}), nil
}

// PutSSOConfig implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) PutSSOConfig(ctx context.Context, req *connect.Request[corev1.PutSSOConfigRequest]) (*connect.Response[corev1.PutSSOConfigResponse], error) {
	const proc = corev1connect.IdentityServicePutSSOConfigProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	config, err := h.uc.PutSSOConfig(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.OrgID(m.GetOrgId()), identity.SSOInput{
		Issuer: m.GetIssuer(), ClientID: m.GetClientId(), ClientSecret: m.GetClientSecret(), EmailDomain: m.GetEmailDomain(),
		DefaultRole: model.Role(m.GetDefaultRole()), Enabled: m.GetEnabled(), TrustIDPMFA: m.GetTrustIdpMfa(),
	})
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.PutSSOConfigResponse{Config: consoleSSOConfig(&config)}), nil
}

// DeleteSSOConfig implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) DeleteSSOConfig(ctx context.Context, req *connect.Request[corev1.DeleteSSOConfigRequest]) (*connect.Response[corev1.DeleteSSOConfigResponse], error) {
	const proc = corev1connect.IdentityServiceDeleteSSOConfigProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.DeleteSSOConfig(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.OrgID(m.GetOrgId())); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteSSOConfigResponse{}), nil
}

// BeginSSOLogin implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) BeginSSOLogin(ctx context.Context, req *connect.Request[corev1.BeginSSOLoginRequest]) (*connect.Response[corev1.BeginSSOLoginResponse], error) {
	const proc = corev1connect.IdentityServiceBeginSSOLoginProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	redirect, err := h.uc.BeginSSOLogin(ctx, consoleClient(req.Msg.GetClient()), req.Msg.GetEmail())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.BeginSSOLoginResponse{AuthorizationUrl: redirect.AuthorizationURL, State: redirect.State}), nil
}

// CompleteSSOLogin implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) CompleteSSOLogin(ctx context.Context, req *connect.Request[corev1.CompleteSSOLoginRequest]) (*connect.Response[corev1.CompleteSSOLoginResponse], error) {
	const proc = corev1connect.IdentityServiceCompleteSSOLoginProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	session, err := h.uc.CompleteSSOLogin(ctx, consoleClient(m.GetClient()), m.GetState(), m.GetBrowserState(), m.GetCode())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.CompleteSSOLoginResponse{Session: consoleIssued(&session)}), nil
}
