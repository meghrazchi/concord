package rpc

import (
	"context"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
)

// MailboxShareUseCases is what the shared mailbox handlers need
// (implemented by *inbox.Service).
type MailboxShareUseCases interface {
	PutMailboxShare(ctx context.Context, p model.Principal, in inbox.PutMailboxShareInput) (model.MailboxShare, error)
	DeleteMailboxShare(ctx context.Context, p model.Principal, domainID, mailboxID, granteeMailboxID string) error
	ListMailboxShares(ctx context.Context, p model.Principal, domainID, mailboxID string) ([]model.MailboxShare, error)
	ListSharesOfMailboxes(ctx context.Context, orgID string, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.MailboxShare, error)
}

var shareRightsToProto = map[model.ShareRights]corev1.MailboxShareRights{
	model.ShareRead:      corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ,
	model.ShareReadWrite: corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ_WRITE,
}

// shareRightsFromProto is the wire form the core's use case parses; an
// unspecified or unknown value is empty, which the use case refuses.
var shareRightsFromProto = map[corev1.MailboxShareRights]string{
	corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ:       string(model.ShareRead),
	corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ_WRITE: string(model.ShareReadWrite),
}

func toMailboxShare(share *model.MailboxShare) *corev1.MailboxShare {
	return &corev1.MailboxShare{
		DomainId: string(share.DomainID), MailboxId: string(share.MailboxID), GranteeMailboxId: string(share.GranteeMailboxID),
		Rights: shareRightsToProto[share.Rights], CreateTime: identTimestamp(share.CreatedAt),
	}
}

// toMailboxShareGrants lists the grants of the mailboxes of one page, in the
// page's order.
func toMailboxShareGrants(mailboxes []inbox.MailboxView, byMailbox map[model.MailboxID][]model.MailboxShare) []*corev1.MailboxShareGrants {
	var out []*corev1.MailboxShareGrants
	for i := range mailboxes {
		shares := byMailbox[mailboxes[i].ID]
		if len(shares) == 0 {
			continue
		}
		grants := make([]*corev1.MailboxShareGrant, len(shares))
		for j := range shares {
			grants[j] = &corev1.MailboxShareGrant{GranteeMailboxId: string(shares[j].GranteeMailboxID), Rights: shareRightsToProto[shares[j].Rights]}
		}
		out = append(out, &corev1.MailboxShareGrants{MailboxId: string(mailboxes[i].ID), Grants: grants})
	}
	return out
}

// PutMailboxShare implements InboxServiceHandler.
func (h *InboxHandler) PutMailboxShare(ctx context.Context, req *connect.Request[corev1.PutMailboxShareRequest]) (*connect.Response[corev1.PutMailboxShareResponse], error) {
	const proc = corev1connect.InboxServicePutMailboxShareProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	share, err := h.uc.PutMailboxShare(ctx, p, inbox.PutMailboxShareInput{
		DomainID: req.Msg.GetDomainId(), MailboxID: req.Msg.GetMailboxId(), GranteeMailboxID: req.Msg.GetGranteeMailboxId(),
		Rights: shareRightsFromProto[req.Msg.GetRights()],
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.PutMailboxShareResponse{Share: toMailboxShare(&share)}), nil
}

// DeleteMailboxShare implements InboxServiceHandler.
func (h *InboxHandler) DeleteMailboxShare(ctx context.Context, req *connect.Request[corev1.DeleteMailboxShareRequest]) (*connect.Response[corev1.DeleteMailboxShareResponse], error) {
	const proc = corev1connect.InboxServiceDeleteMailboxShareProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.DeleteMailboxShare(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId(), req.Msg.GetGranteeMailboxId()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteMailboxShareResponse{}), nil
}

// ListMailboxShares implements InboxServiceHandler.
func (h *InboxHandler) ListMailboxShares(ctx context.Context, req *connect.Request[corev1.ListMailboxSharesRequest]) (*connect.Response[corev1.ListMailboxSharesResponse], error) {
	const proc = corev1connect.InboxServiceListMailboxSharesProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	shares, err := h.uc.ListMailboxShares(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.MailboxShare, len(shares))
	for i := range shares {
		out[i] = toMailboxShare(&shares[i])
	}
	return connect.NewResponse(&corev1.ListMailboxSharesResponse{Shares: out}), nil
}
