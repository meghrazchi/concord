package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func testDNSConnection() *corev1.DNSProviderConnection {
	return &corev1.DNSProviderConnection{
		Id: "dnc_1", DomainId: "dom_1", Provider: "cloudflare", Zone: "example.com",
		Status: corev1.DNSConnectionStatus_DNS_CONNECTION_STATUS_FAILING, LastError: corev1.DNSProviderError_DNS_PROVIDER_ERROR_RATE_LIMITED,
		CreateTime: timestamppb.New(fixedTime), UpdateTime: timestamppb.New(fixedTime),
	}
}

func (f *fakeCore) ListDNSProviders(_ context.Context, r *connect.Request[corev1.ListDNSProvidersRequest]) (*connect.Response[corev1.ListDNSProvidersResponse], error) {
	if err := f.record("ListDNSProviders", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListDNSProvidersResponse{Providers: []*corev1.DNSProvider{{
		Name: "cloudflare", Title: "Cloudflare",
		Fields: []*corev1.DNSCredentialField{{Name: "api_token", Description: "Zone:DNS:Edit token", Required: true}},
	}}}), nil
}

func (f *fakeCore) ConnectDNSProvider(_ context.Context, r *connect.Request[corev1.ConnectDNSProviderRequest]) (*connect.Response[corev1.ConnectDNSProviderResponse], error) {
	if err := f.record("ConnectDNSProvider", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	c := testDNSConnection()
	c.Status, c.LastError = corev1.DNSConnectionStatus_DNS_CONNECTION_STATUS_ACTIVE, corev1.DNSProviderError_DNS_PROVIDER_ERROR_UNSPECIFIED
	return connect.NewResponse(&corev1.ConnectDNSProviderResponse{Connection: c}), nil
}

func (f *fakeCore) GetDNSProviderConnection(_ context.Context, r *connect.Request[corev1.GetDNSProviderConnectionRequest]) (*connect.Response[corev1.GetDNSProviderConnectionResponse], error) {
	if err := f.record("GetDNSProviderConnection", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetDNSProviderConnectionResponse{Connection: testDNSConnection()}), nil
}

func (f *fakeCore) ListDNSProviderConnections(_ context.Context, r *connect.Request[corev1.ListDNSProviderConnectionsRequest]) (*connect.Response[corev1.ListDNSProviderConnectionsResponse], error) {
	if err := f.record("ListDNSProviderConnections", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListDNSProviderConnectionsResponse{Connections: []*corev1.DNSProviderConnection{testDNSConnection()}, Page: f.page()}), nil
}

func (f *fakeCore) DeleteDNSProviderConnection(_ context.Context, r *connect.Request[corev1.DeleteDNSProviderConnectionRequest]) (*connect.Response[corev1.DeleteDNSProviderConnectionResponse], error) {
	if err := f.record("DeleteDNSProviderConnection", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteDNSProviderConnectionResponse{}), nil
}

func (f *fakeCore) ApplyDNSPlan(_ context.Context, r *connect.Request[corev1.ApplyDNSPlanRequest]) (*connect.Response[corev1.ApplyDNSPlanResponse], error) {
	if err := f.record("ApplyDNSPlan", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	c := testDNSConnection()
	c.Status, c.LastError, c.LastApplyTime = corev1.DNSConnectionStatus_DNS_CONNECTION_STATUS_ACTIVE, corev1.DNSProviderError_DNS_PROVIDER_ERROR_UNSPECIFIED, timestamppb.New(fixedTime)
	return connect.NewResponse(&corev1.ApplyDNSPlanResponse{
		Domain: testDomain(), Connection: c, DryRun: r.Msg.GetDryRun(),
		Changes: []*corev1.DNSApplyChange{
			{Record: testRecord(), Action: corev1.DNSApplyAction_DNS_APPLY_ACTION_UPDATE, PreviousValues: []string{"v=spf1 mx -all"}},
			{Record: testRecord(), Action: corev1.DNSApplyAction_DNS_APPLY_ACTION_CONFLICT, Reason: "spf_multiple", Detail: "keep one"},
		},
	}), nil
}
