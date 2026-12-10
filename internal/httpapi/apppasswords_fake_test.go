package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const appPasswordSecretCanary = "abcdefghijklmnopqrstuvwxyz234567abcd"

func testAppPassword() *corev1.AppPassword {
	return &corev1.AppPassword{Id: "apw_1", MailboxId: "mbx_1", Label: "Pixel 9", CreateTime: timestamppb.New(fixedTime)}
}

func (f *fakeCore) CreateAppPassword(_ context.Context, r *connect.Request[corev1.CreateAppPasswordRequest]) (*connect.Response[corev1.CreateAppPasswordResponse], error) {
	if err := f.record("CreateAppPassword", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateAppPasswordResponse{AppPassword: testAppPassword(), Secret: appPasswordSecretCanary}), nil
}

func (f *fakeCore) ListAppPasswords(_ context.Context, r *connect.Request[corev1.ListAppPasswordsRequest]) (*connect.Response[corev1.ListAppPasswordsResponse], error) {
	if err := f.record("ListAppPasswords", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	revoked := testAppPassword()
	revoked.Id, revoked.RevokeTime, revoked.LastUsedTime = "apw_2", timestamppb.New(fixedTime), timestamppb.New(fixedTime)
	return connect.NewResponse(&corev1.ListAppPasswordsResponse{AppPasswords: []*corev1.AppPassword{testAppPassword(), revoked}, Page: f.page()}), nil
}

func (f *fakeCore) RevokeAppPassword(_ context.Context, r *connect.Request[corev1.RevokeAppPasswordRequest]) (*connect.Response[corev1.RevokeAppPasswordResponse], error) {
	if err := f.record("RevokeAppPassword", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RevokeAppPasswordResponse{AppPassword: testAppPassword()}), nil
}
