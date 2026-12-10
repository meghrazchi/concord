package rpc

import (
	"context"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
)

// MailboxDataUseCases is what the mailbox erase and export handlers need
// (implemented by *inbox.Service).
type MailboxDataUseCases interface {
	RequestMailboxData(ctx context.Context, p model.Principal, domainID, mailboxID string, kind model.MailboxDataRequestKind, key string) (model.MailboxDataRequest, error)
	GetMailboxDataRequest(ctx context.Context, p model.Principal, domainID, mailboxID, requestID string) (model.MailboxDataRequest, error)
	ListMailboxDataRequests(ctx context.Context, p model.Principal, domainID, mailboxID string, page model.PageRequest) (model.Page[model.MailboxDataRequest], error)
	ListDomainMailboxDataWork(ctx context.Context, orgID, domainID string) ([]inbox.MailboxDataWork, error)
	CompleteMailboxDataRequest(ctx context.Context, orgID, mailboxID, requestID string, result model.MailboxDataResult) (bool, error)
}

var dataRequestKinds = map[model.MailboxDataRequestKind]corev1.MailboxDataRequestKind{
	model.DataRequestErase:  corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE,
	model.DataRequestExport: corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT,
}

var dataRequestKindsFromWire = map[corev1.MailboxDataRequestKind]model.MailboxDataRequestKind{
	corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE:  model.DataRequestErase,
	corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT: model.DataRequestExport,
}

var dataRequestStatuses = map[model.MailboxDataRequestStatus]corev1.MailboxDataRequestStatus{
	model.DataRequestPending:   corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_PENDING,
	model.DataRequestCompleted: corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED,
	model.DataRequestFailed:    corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_FAILED,
	model.DataRequestExpired:   corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_EXPIRED,
}

var dataRequestStatusesFromWire = map[corev1.MailboxDataRequestStatus]model.MailboxDataRequestStatus{
	corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED: model.DataRequestCompleted,
	corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_FAILED:    model.DataRequestFailed,
	corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_EXPIRED:   model.DataRequestExpired,
}

// toMailboxDataRequest carries the download link, a bearer credential for
// the tenant that asked; it is never logged.
func toMailboxDataRequest(r *model.MailboxDataRequest) *corev1.MailboxDataRequest {
	return &corev1.MailboxDataRequest{
		Id: string(r.ID), DomainId: string(r.DomainID), MailboxId: string(r.MailboxID),
		Kind: dataRequestKinds[r.Kind], Status: dataRequestStatuses[r.Status],
		CreateTime: identTimestamp(r.RequestedAt), CompleteTime: identTimestamp(r.CompletedAt),
		MessageCount: r.MessageCount, SizeBytes: r.SizeBytes, DownloadUrl: r.DownloadURL,
		ExpireTime: identTimestamp(r.ExpiresAt), FailureCode: r.FailureCode,
	}
}

// CreateMailboxDataRequest implements InboxServiceHandler.
func (h *InboxHandler) CreateMailboxDataRequest(ctx context.Context, req *connect.Request[corev1.CreateMailboxDataRequestRequest]) (*connect.Response[corev1.CreateMailboxDataRequestResponse], error) {
	const proc = corev1connect.InboxServiceCreateMailboxDataRequestProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	created, err := h.uc.RequestMailboxData(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId(),
		dataRequestKindsFromWire[req.Msg.GetKind()], req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateMailboxDataRequestResponse{Request: toMailboxDataRequest(&created)}), nil
}

// GetMailboxDataRequest implements InboxServiceHandler.
func (h *InboxHandler) GetMailboxDataRequest(ctx context.Context, req *connect.Request[corev1.GetMailboxDataRequestRequest]) (*connect.Response[corev1.GetMailboxDataRequestResponse], error) {
	const proc = corev1connect.InboxServiceGetMailboxDataRequestProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	found, err := h.uc.GetMailboxDataRequest(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId(), req.Msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetMailboxDataRequestResponse{Request: toMailboxDataRequest(&found)}), nil
}

// ListMailboxDataRequests implements InboxServiceHandler.
func (h *InboxHandler) ListMailboxDataRequests(ctx context.Context, req *connect.Request[corev1.ListMailboxDataRequestsRequest]) (*connect.Response[corev1.ListMailboxDataRequestsResponse], error) {
	const proc = corev1connect.InboxServiceListMailboxDataRequestsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListMailboxDataRequests(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.MailboxDataRequest, len(page.Items))
	for i := range page.Items {
		out[i] = toMailboxDataRequest(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListMailboxDataRequestsResponse{Requests: out, Page: identPageResponse(page.NextCursor)}), nil
}

// ListDomainMailboxDataWork implements InboxSyncServiceHandler.
func (h *InboxHandler) ListDomainMailboxDataWork(ctx context.Context, req *connect.Request[corev1.ListDomainMailboxDataWorkRequest]) (*connect.Response[corev1.ListDomainMailboxDataWorkResponse], error) {
	const proc = corev1connect.InboxSyncServiceListDomainMailboxDataWorkProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	work, err := h.uc.ListDomainMailboxDataWork(ctx, req.Msg.GetOrgId(), req.Msg.GetDomainId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.MailboxDataWork, len(work))
	for i := range work {
		out[i] = &corev1.MailboxDataWork{Request: toMailboxDataRequest(&work[i].MailboxDataRequest), Address: work[i].Address}
	}
	return connect.NewResponse(&corev1.ListDomainMailboxDataWorkResponse{Work: out}), nil
}

// CompleteMailboxDataRequest implements InboxSyncServiceHandler.
func (h *InboxHandler) CompleteMailboxDataRequest(ctx context.Context, req *connect.Request[corev1.CompleteMailboxDataRequestRequest]) (*connect.Response[corev1.CompleteMailboxDataRequestResponse], error) {
	const proc = corev1connect.InboxSyncServiceCompleteMailboxDataRequestProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	result := model.MailboxDataResult{
		Status: dataRequestStatusesFromWire[req.Msg.GetStatus()], MessageCount: req.Msg.GetMessageCount(), SizeBytes: req.Msg.GetSizeBytes(),
		DownloadURL: req.Msg.GetDownloadUrl(), FailureCode: req.Msg.GetFailureCode(),
	}
	if ts := req.Msg.GetExpireTime(); ts != nil {
		result.ExpiresAt = ts.AsTime()
	}
	applied, err := h.uc.CompleteMailboxDataRequest(ctx, req.Msg.GetOrgId(), req.Msg.GetMailboxId(), req.Msg.GetRequestId(), result)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CompleteMailboxDataRequestResponse{Applied: applied}), nil
}
