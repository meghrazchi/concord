package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const dataRequestLinkCanary = "https://files.example/export.mbox?signature=canary"

func testDataRequest() *corev1.MailboxDataRequest {
	return &corev1.MailboxDataRequest{
		Id: "mdr_1", DomainId: "dom_1", MailboxId: "mbx_1",
		Kind:   corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT,
		Status: corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED, CreateTime: timestamppb.New(fixedTime),
		CompleteTime: timestamppb.New(fixedTime), MessageCount: 3, SizeBytes: 2048, DownloadUrl: dataRequestLinkCanary,
		ExpireTime: timestamppb.New(fixedTime),
	}
}

func (f *fakeCore) CreateMailboxDataRequest(_ context.Context, r *connect.Request[corev1.CreateMailboxDataRequestRequest]) (*connect.Response[corev1.CreateMailboxDataRequestResponse], error) {
	if err := f.record("CreateMailboxDataRequest", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	pending := &corev1.MailboxDataRequest{
		Id: "mdr_2", DomainId: r.Msg.GetDomainId(), MailboxId: r.Msg.GetMailboxId(), Kind: r.Msg.GetKind(),
		Status: corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_PENDING, CreateTime: timestamppb.New(fixedTime),
	}
	return connect.NewResponse(&corev1.CreateMailboxDataRequestResponse{Request: pending}), nil
}

func (f *fakeCore) GetMailboxDataRequest(_ context.Context, r *connect.Request[corev1.GetMailboxDataRequestRequest]) (*connect.Response[corev1.GetMailboxDataRequestResponse], error) {
	if err := f.record("GetMailboxDataRequest", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetMailboxDataRequestResponse{Request: testDataRequest()}), nil
}

func (f *fakeCore) ListMailboxDataRequests(_ context.Context, r *connect.Request[corev1.ListMailboxDataRequestsRequest]) (*connect.Response[corev1.ListMailboxDataRequestsResponse], error) {
	if err := f.record("ListMailboxDataRequests", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListMailboxDataRequestsResponse{Requests: []*corev1.MailboxDataRequest{testDataRequest()}, Page: f.page()}), nil
}
