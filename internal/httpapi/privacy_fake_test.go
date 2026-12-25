package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func (f *fakeCore) ListEvents(_ context.Context, r *connect.Request[corev1.ListEventsRequest]) (*connect.Response[corev1.ListEventsResponse], error) {
	if err := f.record("ListEvents", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListEventsResponse{
		Events: []*corev1.AuditEvent{{Id: "aud_1", ActorType: "user", ActorId: "usr_1", Action: "domain.create", ResultReason: "OK", OccurTime: timestamppb.New(creditTime)}},
		Page:   &corev1.PageResponse{NextPageToken: "next"},
	}), nil
}

func fakeExport() *corev1.PrivacyExport {
	return &corev1.PrivacyExport{Id: "pex_1", Subject: "organization", Status: "completed", SizeBytes: 3, CreateTime: timestamppb.New(creditTime)}
}

func (f *fakeCore) CreateExport(_ context.Context, r *connect.Request[corev1.CreateExportRequest]) (*connect.Response[corev1.CreateExportResponse], error) {
	if err := f.record("CreateExport", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateExportResponse{Export: fakeExport()}), nil
}

func (f *fakeCore) GetExport(_ context.Context, r *connect.Request[corev1.GetExportRequest]) (*connect.Response[corev1.GetExportResponse], error) {
	if err := f.record("GetExport", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetExportResponse{Export: fakeExport()}), nil
}

func (f *fakeCore) ListExports(_ context.Context, r *connect.Request[corev1.ListExportsRequest]) (*connect.Response[corev1.ListExportsResponse], error) {
	if err := f.record("ListExports", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListExportsResponse{Exports: []*corev1.PrivacyExport{fakeExport()}, Page: &corev1.PageResponse{}}), nil
}

func (f *fakeCore) DownloadExport(_ context.Context, r *connect.Request[corev1.DownloadExportRequest]) (*connect.Response[corev1.DownloadExportResponse], error) {
	if err := f.record("DownloadExport", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DownloadExportResponse{Content: []byte("zip"), FileName: "pex_1.zip"}), nil
}
