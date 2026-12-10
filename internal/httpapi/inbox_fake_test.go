package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const routeSecretCanary = "whsec_canary-route-secret"

func testMailbox() *corev1.Mailbox {
	return &corev1.Mailbox{
		Id: "mbx_1", DomainId: "dom_1", LocalPart: "ana", Address: "ana@example.com", QuotaBytes: 1 << 30,
		Active: true, Status: corev1.MailboxStatus_MAILBOX_STATUS_PROVISIONING,
		CreateTime: timestamppb.New(fixedTime), UpdateTime: timestamppb.New(fixedTime),
	}
}

func testAlias() *corev1.Alias {
	return &corev1.Alias{
		Id: "als_1", DomainId: "dom_1", LocalPart: "sales", Address: "sales@example.com",
		Targets: []string{"ana@example.com"}, CreateTime: timestamppb.New(fixedTime),
	}
}

func testRoute() *corev1.InboundRoute {
	return &corev1.InboundRoute{
		Id: "rte_1", DomainId: "dom_1", MatchPattern: "reply+*", WebhookUrl: "https://app.example.com/hooks/mail",
		StripReplies: true, CreateTime: timestamppb.New(fixedTime),
	}
}

func testInbound(enabled bool) *corev1.InboundSettings {
	return &corev1.InboundSettings{DomainId: "dom_1", Enabled: enabled, Shard: "default", UpdateTime: timestamppb.New(fixedTime)}
}

func (f *fakeCore) GetInboundSettings(_ context.Context, r *connect.Request[corev1.GetInboundSettingsRequest]) (*connect.Response[corev1.GetInboundSettingsResponse], error) {
	if err := f.record("GetInboundSettings", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetInboundSettingsResponse{Settings: &corev1.InboundSettings{DomainId: r.Msg.GetDomainId()}}), nil
}

func (f *fakeCore) UpdateInboundSettings(_ context.Context, r *connect.Request[corev1.UpdateInboundSettingsRequest]) (*connect.Response[corev1.UpdateInboundSettingsResponse], error) {
	if err := f.record("UpdateInboundSettings", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpdateInboundSettingsResponse{Settings: testInbound(r.Msg.GetEnabled())}), nil
}

func (f *fakeCore) CreateMailbox(_ context.Context, r *connect.Request[corev1.CreateMailboxRequest]) (*connect.Response[corev1.CreateMailboxResponse], error) {
	if err := f.record("CreateMailbox", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateMailboxResponse{Mailbox: testMailbox()}), nil
}

func (f *fakeCore) GetMailbox(_ context.Context, r *connect.Request[corev1.GetMailboxRequest]) (*connect.Response[corev1.GetMailboxResponse], error) {
	if err := f.record("GetMailbox", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	m := testMailbox()
	m.Status, m.StatusReason, m.OwnerUserId = corev1.MailboxStatus_MAILBOX_STATUS_FAILED, "rejected", "usr_1"
	return connect.NewResponse(&corev1.GetMailboxResponse{Mailbox: m}), nil
}

func (f *fakeCore) ListMailboxes(_ context.Context, r *connect.Request[corev1.ListMailboxesRequest]) (*connect.Response[corev1.ListMailboxesResponse], error) {
	if err := f.record("ListMailboxes", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListMailboxesResponse{Mailboxes: []*corev1.Mailbox{testMailbox()}, Page: f.page()}), nil
}

func (f *fakeCore) UpdateMailbox(_ context.Context, r *connect.Request[corev1.UpdateMailboxRequest]) (*connect.Response[corev1.UpdateMailboxResponse], error) {
	if err := f.record("UpdateMailbox", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpdateMailboxResponse{Mailbox: testMailbox()}), nil
}

func (f *fakeCore) DeleteMailbox(_ context.Context, r *connect.Request[corev1.DeleteMailboxRequest]) (*connect.Response[corev1.DeleteMailboxResponse], error) {
	if err := f.record("DeleteMailbox", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteMailboxResponse{}), nil
}

func (f *fakeCore) CreateAlias(_ context.Context, r *connect.Request[corev1.CreateAliasRequest]) (*connect.Response[corev1.CreateAliasResponse], error) {
	if err := f.record("CreateAlias", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateAliasResponse{Alias: testAlias()}), nil
}

func (f *fakeCore) ListAliases(_ context.Context, r *connect.Request[corev1.ListAliasesRequest]) (*connect.Response[corev1.ListAliasesResponse], error) {
	if err := f.record("ListAliases", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListAliasesResponse{Aliases: []*corev1.Alias{testAlias(), {Id: "als_2", LocalPart: "*"}}, Page: f.page()}), nil
}

func (f *fakeCore) DeleteAlias(_ context.Context, r *connect.Request[corev1.DeleteAliasRequest]) (*connect.Response[corev1.DeleteAliasResponse], error) {
	if err := f.record("DeleteAlias", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteAliasResponse{}), nil
}

func (f *fakeCore) CreateInboundRoute(_ context.Context, r *connect.Request[corev1.CreateInboundRouteRequest]) (*connect.Response[corev1.CreateInboundRouteResponse], error) {
	if err := f.record("CreateInboundRoute", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateInboundRouteResponse{Route: testRoute(), SigningSecret: routeSecretCanary}), nil
}

func (f *fakeCore) GetInboundRoute(_ context.Context, r *connect.Request[corev1.GetInboundRouteRequest]) (*connect.Response[corev1.GetInboundRouteResponse], error) {
	if err := f.record("GetInboundRoute", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetInboundRouteResponse{Route: testRoute()}), nil
}

func (f *fakeCore) ListInboundRoutes(_ context.Context, r *connect.Request[corev1.ListInboundRoutesRequest]) (*connect.Response[corev1.ListInboundRoutesResponse], error) {
	if err := f.record("ListInboundRoutes", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListInboundRoutesResponse{Routes: []*corev1.InboundRoute{testRoute()}, Page: f.page()}), nil
}

func (f *fakeCore) DeleteInboundRoute(_ context.Context, r *connect.Request[corev1.DeleteInboundRouteRequest]) (*connect.Response[corev1.DeleteInboundRouteResponse], error) {
	if err := f.record("DeleteInboundRoute", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteInboundRouteResponse{}), nil
}

// SearchMail returns two hits per page; the page token is the offset.
func (f *fakeCore) SearchMail(_ context.Context, r *connect.Request[corev1.SearchMailRequest]) (*connect.Response[corev1.SearchMailResponse], error) {
	if err := f.record("SearchMail", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	res := &corev1.SearchMailResponse{EstimatedTotal: 3, Hits: []*corev1.MailHit{testMailHit("m1")}}
	if r.Msg.GetPage().GetPageToken() == "" {
		res.Hits = append(res.Hits, testMailHit("m2"))
		res.Page = &corev1.PageResponse{NextPageToken: "cursor-2"}
	}
	return connect.NewResponse(res), nil
}

func testMailHit(messageID string) *corev1.MailHit {
	return &corev1.MailHit{
		MailboxId: "mbx_1", MessageId: messageID, Folder: "inbox", FromAddress: "bo@sender.example", Subject: "hello",
		ReceiveTime: timestamppb.New(fixedTime), Unread: true, SizeBytes: 321,
	}
}
