package rpc

import (
	"context"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
)

// The passkey (WebAuthn) calls of IdentityService. The options and the
// authenticator's answers are opaque JSON to this layer: the identity
// service builds and verifies them.

func consolePasskey(p *model.Passkey) *corev1.Passkey {
	return &corev1.Passkey{
		Id: string(p.ID), Name: p.Name, CreateTime: identTimestamp(p.CreatedAt), LastUsedTime: identTimestamp(p.LastUsedAt),
		BackupEligible: p.BackupEligible, BackupState: p.BackupState, Transports: p.Transports,
		CloneSuspectedTime: identTimestamp(p.CloneSuspectedAt),
	}
}

// BeginPasskeyRegistration implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) BeginPasskeyRegistration(ctx context.Context, req *connect.Request[corev1.BeginPasskeyRegistrationRequest]) (*connect.Response[corev1.BeginPasskeyRegistrationResponse], error) {
	const proc = corev1connect.IdentityServiceBeginPasskeyRegistrationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	ceremony, err := h.uc.BeginPasskeyRegistration(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetPassword())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.BeginPasskeyRegistrationResponse{ChallengeToken: ceremony.ChallengeToken, OptionsJson: ceremony.OptionsJSON}), nil
}

// FinishPasskeyRegistration implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) FinishPasskeyRegistration(ctx context.Context, req *connect.Request[corev1.FinishPasskeyRegistrationRequest]) (*connect.Response[corev1.FinishPasskeyRegistrationResponse], error) {
	const proc = corev1connect.IdentityServiceFinishPasskeyRegistrationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	added, err := h.uc.FinishPasskeyRegistration(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetChallengeToken(), m.GetName(), m.GetCredentialJson())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.FinishPasskeyRegistrationResponse{Passkey: consolePasskey(&added.Passkey), Session: consoleIssued(&added.Session), RecoveryCodes: added.RecoveryCodes}), nil
}

// BeginPasskeyLogin implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) BeginPasskeyLogin(ctx context.Context, req *connect.Request[corev1.BeginPasskeyLoginRequest]) (*connect.Response[corev1.BeginPasskeyLoginResponse], error) {
	const proc = corev1connect.IdentityServiceBeginPasskeyLoginProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	ceremony, err := h.uc.BeginPasskeyLogin(ctx, consoleClient(m.GetClient()), m.GetMfaToken())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.BeginPasskeyLoginResponse{ChallengeToken: ceremony.ChallengeToken, OptionsJson: ceremony.OptionsJSON}), nil
}

// FinishPasskeyLogin implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) FinishPasskeyLogin(ctx context.Context, req *connect.Request[corev1.FinishPasskeyLoginRequest]) (*connect.Response[corev1.FinishPasskeyLoginResponse], error) {
	const proc = corev1connect.IdentityServiceFinishPasskeyLoginProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	ns, err := h.uc.FinishPasskeyLogin(ctx, consoleClient(m.GetClient()), m.GetChallengeToken(), m.GetMfaToken(), m.GetCredentialJson())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.FinishPasskeyLoginResponse{Session: consoleIssued(&ns)}), nil
}

// ListPasskeys implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ListPasskeys(ctx context.Context, req *connect.Request[corev1.ListPasskeysRequest]) (*connect.Response[corev1.ListPasskeysResponse], error) {
	const proc = corev1connect.IdentityServiceListPasskeysProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	list, err := h.uc.ListPasskeys(ctx, req.Msg.GetSessionToken())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	out := make([]*corev1.Passkey, 0, len(list))
	for i := range list {
		out = append(out, consolePasskey(&list[i]))
	}
	return connect.NewResponse(&corev1.ListPasskeysResponse{Passkeys: out}), nil
}

// DeletePasskey implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) DeletePasskey(ctx context.Context, req *connect.Request[corev1.DeletePasskeyRequest]) (*connect.Response[corev1.DeletePasskeyResponse], error) {
	const proc = corev1connect.IdentityServiceDeletePasskeyProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	ns, err := h.uc.DeletePasskey(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.PasskeyID(m.GetPasskeyId()), m.GetPassword())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.DeletePasskeyResponse{Session: consoleIssued(&ns)}), nil
}
