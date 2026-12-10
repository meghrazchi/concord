package rpc

import (
	"context"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
)

// AppPasswordUseCases is what the app password handlers need (implemented
// by *inbox.Service).
type AppPasswordUseCases interface {
	CreateAppPassword(ctx context.Context, p model.Principal, in inbox.CreateAppPasswordInput) (inbox.CreatedAppPassword, error)
	ListAppPasswords(ctx context.Context, p model.Principal, domainID, mailboxID string, page model.PageRequest) (model.Page[model.AppPassword], error)
	RevokeAppPassword(ctx context.Context, p model.Principal, domainID, mailboxID, id, key string) (model.AppPassword, error)
	ListMailboxAppPasswords(ctx context.Context, orgID string, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.AppPassword, error)
}

// toAppPassword never carries the secret or its hash.
func toAppPassword(a *model.AppPassword) *corev1.AppPassword {
	return &corev1.AppPassword{
		Id: string(a.ID), MailboxId: string(a.MailboxID), Label: a.Label, CreateTime: identTimestamp(a.CreatedAt),
		LastUsedTime: identTimestamp(a.LastUsedAt), RevokeTime: identTimestamp(a.RevokedAt),
	}
}

// toAppPasswordHashes lists the hashes of the mailboxes of one page, in the
// page's order.
func toAppPasswordHashes(mailboxes []inbox.MailboxView, byMailbox map[model.MailboxID][]model.AppPassword) []*corev1.MailboxAppPasswordHashes {
	var out []*corev1.MailboxAppPasswordHashes
	for i := range mailboxes {
		active := byMailbox[mailboxes[i].ID]
		if len(active) == 0 {
			continue
		}
		hashes := make([]*corev1.AppPasswordHash, len(active))
		for j := range active {
			hashes[j] = &corev1.AppPasswordHash{Id: string(active[j].ID), SecretHash: active[j].SecretHash}
		}
		out = append(out, &corev1.MailboxAppPasswordHashes{MailboxId: string(mailboxes[i].ID), Hashes: hashes})
	}
	return out
}

// CreateAppPassword implements InboxServiceHandler.
func (h *InboxHandler) CreateAppPassword(ctx context.Context, req *connect.Request[corev1.CreateAppPasswordRequest]) (*connect.Response[corev1.CreateAppPasswordResponse], error) {
	const proc = corev1connect.InboxServiceCreateAppPasswordProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxCredential)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	created, err := h.uc.CreateAppPassword(ctx, p, inbox.CreateAppPasswordInput{
		DomainID: req.Msg.GetDomainId(), MailboxID: req.Msg.GetMailboxId(), Label: req.Msg.GetLabel(),
		IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateAppPasswordResponse{AppPassword: toAppPassword(&created.AppPassword), Secret: created.Secret}), nil
}

// ListAppPasswords implements InboxServiceHandler.
func (h *InboxHandler) ListAppPasswords(ctx context.Context, req *connect.Request[corev1.ListAppPasswordsRequest]) (*connect.Response[corev1.ListAppPasswordsResponse], error) {
	const proc = corev1connect.InboxServiceListAppPasswordsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListAppPasswords(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.AppPassword, len(page.Items))
	for i := range page.Items {
		out[i] = toAppPassword(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListAppPasswordsResponse{AppPasswords: out, Page: identPageResponse(page.NextCursor)}), nil
}

// RevokeAppPassword implements InboxServiceHandler.
func (h *InboxHandler) RevokeAppPassword(ctx context.Context, req *connect.Request[corev1.RevokeAppPasswordRequest]) (*connect.Response[corev1.RevokeAppPasswordResponse], error) {
	const proc = corev1connect.InboxServiceRevokeAppPasswordProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxCredential)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	revoked, err := h.uc.RevokeAppPassword(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId(), req.Msg.GetAppPasswordId(), req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RevokeAppPasswordResponse{AppPassword: toAppPassword(&revoked)}), nil
}
