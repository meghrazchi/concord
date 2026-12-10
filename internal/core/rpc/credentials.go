package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
)

// CredentialUseCases is what the credential handler needs (implemented by
// *credential.Service).
type CredentialUseCases interface {
	// Create creates a credential.
	Create(ctx context.Context, p model.Principal, in credential.CreateInput) (credential.Created, error)
	// Revoke revokes a credential.
	Revoke(ctx context.Context, p model.Principal, id, idempotencyKey string) (model.Credential, error)
	// List lists credentials.
	List(ctx context.Context, p model.Principal, includeRevoked bool, page model.PageRequest) (model.Page[model.Credential], error)
}

// CredentialHandler implements corev1connect.CredentialServiceHandler.
type CredentialHandler struct {
	uc     CredentialUseCases
	log    *slog.Logger
	shared SharedAccessProvider
}

// SharedAccessProvider lists the shared mailboxes a mailbox principal may
// open (implemented by *inbox.Service).
type SharedAccessProvider interface {
	SharedAccessOf(ctx context.Context, p model.Principal) ([]inbox.SharedAccess, error)
}

// UseSharedAccess makes AuthenticateMailbox answer with the shared
// mailboxes of the principal; without it the answer lists none.
func (h *CredentialHandler) UseSharedAccess(provider SharedAccessProvider) { h.shared = provider }

var _ corev1connect.CredentialServiceHandler = (*CredentialHandler)(nil)

// NewCredentialHandler returns the CredentialService handler (log may be
// nil).
func NewCredentialHandler(uc CredentialUseCases, log *slog.Logger) *CredentialHandler {
	return &CredentialHandler{uc: uc, log: orDiscard(log)}
}

// Authenticate returns the principal the interceptor resolved from the
// forwarded key.
func (h *CredentialHandler) Authenticate(ctx context.Context, _ *connect.Request[corev1.AuthenticateRequest]) (*connect.Response[corev1.AuthenticateResponse], error) {
	p, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, corev1connect.CredentialServiceAuthenticateProcedure, err)
	}
	if p.Kind == model.CredentialMailbox { // defense in depth: the interceptor refuses it first
		return nil, identFail(ctx, h.log, corev1connect.CredentialServiceAuthenticateProcedure, model.ErrUnauthenticated)
	}
	return connect.NewResponse(&corev1.AuthenticateResponse{Principal: identPrincipal(p)}), nil
}

// AuthenticateMailbox returns the mail-client principal the interceptor
// resolved from the forwarded mailbox bearer token. A key of any other kind
// is refused the same way as an unknown one.
func (h *CredentialHandler) AuthenticateMailbox(ctx context.Context, _ *connect.Request[corev1.AuthenticateMailboxRequest]) (*connect.Response[corev1.AuthenticateMailboxResponse], error) {
	p, err := RequirePrincipal(ctx)
	if err == nil && p.Kind != model.CredentialMailbox {
		err = model.ErrUnauthenticated
	}
	if err != nil {
		return nil, identFail(ctx, h.log, corev1connect.CredentialServiceAuthenticateMailboxProcedure, err)
	}
	response := &corev1.AuthenticateMailboxResponse{Principal: identPrincipal(p)}
	if h.shared != nil {
		access, err := h.shared.SharedAccessOf(ctx, p)
		if err != nil {
			return nil, identFail(ctx, h.log, corev1connect.CredentialServiceAuthenticateMailboxProcedure, err)
		}
		for _, a := range access {
			response.SharedAccess = append(response.SharedAccess, &corev1.SharedMailboxAccess{Address: a.Address, Write: a.Rights.Writes()})
		}
	}
	return connect.NewResponse(response), nil
}

// CreateCredential creates a key; the full key is in the response once.
func (h *CredentialHandler) CreateCredential(ctx context.Context, req *connect.Request[corev1.CreateCredentialRequest]) (*connect.Response[corev1.CreateCredentialResponse], error) {
	const proc = corev1connect.CredentialServiceCreateCredentialProcedure
	p, err := RequirePrincipal(ctx, model.ScopeCredentialWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m := req.Msg
	kind := identKindFromProto(m.GetKind())
	if !kind.Valid() {
		return nil, identFail(ctx, h.log, proc, model.Invalid("kind", "must be LIVE, TEST, SMTP or MCP"))
	}
	created, err := h.uc.Create(ctx, p, credential.CreateInput{
		Name: m.GetName(), Kind: kind, Scopes: m.GetScopes(), DomainID: m.GetDomainId(),
		AllowedFrom: m.GetAllowedFrom(), IdempotencyKey: m.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateCredentialResponse{
		Credential: identCredential(&created.Credential),
		Secret:     created.Secret,
	}), nil
}

// RevokeCredential revokes a key.
func (h *CredentialHandler) RevokeCredential(ctx context.Context, req *connect.Request[corev1.RevokeCredentialRequest]) (*connect.Response[corev1.RevokeCredentialResponse], error) {
	const proc = corev1connect.CredentialServiceRevokeCredentialProcedure
	p, err := RequirePrincipal(ctx, model.ScopeCredentialWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	c, err := h.uc.Revoke(ctx, p, req.Msg.GetCredentialId(), req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RevokeCredentialResponse{Credential: identCredential(&c)}), nil
}

// ListCredentials lists keys without secrets.
func (h *CredentialHandler) ListCredentials(ctx context.Context, req *connect.Request[corev1.ListCredentialsRequest]) (*connect.Response[corev1.ListCredentialsResponse], error) {
	const proc = corev1connect.CredentialServiceListCredentialsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeCredentialWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.List(ctx, p, req.Msg.GetIncludeRevoked(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.Credential, len(page.Items))
	for i := range page.Items {
		out[i] = identCredential(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListCredentialsResponse{Credentials: out, Page: identPageResponse(page.NextCursor)}), nil
}
