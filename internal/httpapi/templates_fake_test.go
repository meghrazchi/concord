package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func testTemplate() *corev1.Template {
	return &corev1.Template{
		Id: "tpl_1", Slug: "receipt", Name: "Receipt", Stream: corev1.Stream_STREAM_TRANSACTIONAL,
		ActiveVersion: 2, CreatedAt: timestamppb.New(fixedTime),
	}
}

func testTemplateVersion() *corev1.TemplateVersion {
	return &corev1.TemplateVersion{
		Id: "tpv_1", Number: 2, Subject: "Order {{ id }}", Html: "<p>{{ id }}</p>", Text: "{{ id }}",
		RequiredVariables: []string{"id"}, CreatedAt: timestamppb.New(fixedTime),
	}
}

func testTemplatePreview() *corev1.TemplatePreview {
	return &corev1.TemplatePreview{
		Subject: "Order [id]", Html: "<p>[id]</p>", Text: "[id]", RequiredVariables: []string{"id"}, MissingVariables: []string{"id"},
		Lint: &corev1.LintMessageResponse{Score: 1.5, Verdict: corev1.ContentVerdict_CONTENT_VERDICT_PASS, WarnScore: 3, RejectScore: 5},
	}
}

func (f *fakeCore) UpsertTemplate(_ context.Context, r *connect.Request[corev1.UpsertTemplateRequest]) (*connect.Response[corev1.UpsertTemplateResponse], error) {
	if err := f.record("UpsertTemplate", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpsertTemplateResponse{Template: testTemplate(), Version: testTemplateVersion(), Lint: testTemplatePreview().GetLint()}), nil
}

func (f *fakeCore) GetTemplate(_ context.Context, r *connect.Request[corev1.GetTemplateRequest]) (*connect.Response[corev1.GetTemplateResponse], error) {
	if err := f.record("GetTemplate", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	if r.Msg.GetTemplateId() == "tpl_empty" {
		return connect.NewResponse(&corev1.GetTemplateResponse{Template: testTemplate()}), nil
	}
	return connect.NewResponse(&corev1.GetTemplateResponse{Template: testTemplate(), Version: testTemplateVersion()}), nil
}

func (f *fakeCore) ListTemplates(_ context.Context, r *connect.Request[corev1.ListTemplatesRequest]) (*connect.Response[corev1.ListTemplatesResponse], error) {
	if err := f.record("ListTemplates", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListTemplatesResponse{Templates: []*corev1.Template{testTemplate()}, Page: f.page()}), nil
}

func (f *fakeCore) ListTemplateVersions(_ context.Context, r *connect.Request[corev1.ListTemplateVersionsRequest]) (*connect.Response[corev1.ListTemplateVersionsResponse], error) {
	if err := f.record("ListTemplateVersions", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListTemplateVersionsResponse{Versions: []*corev1.TemplateVersion{testTemplateVersion(), {Id: "tpv_0", Number: 1}}, Page: f.page()}), nil
}

func (f *fakeCore) PreviewTemplate(_ context.Context, r *connect.Request[corev1.PreviewTemplateRequest]) (*connect.Response[corev1.PreviewTemplateResponse], error) {
	if err := f.record("PreviewTemplate", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PreviewTemplateResponse{Preview: testTemplatePreview()}), nil
}

func (f *fakeCore) ValidateTemplate(_ context.Context, r *connect.Request[corev1.ValidateTemplateRequest]) (*connect.Response[corev1.ValidateTemplateResponse], error) {
	if err := f.record("ValidateTemplate", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	preview := testTemplatePreview()
	preview.Lint, preview.RequiredVariables, preview.MissingVariables = nil, nil, nil
	return connect.NewResponse(&corev1.ValidateTemplateResponse{Preview: preview}), nil
}

func (f *fakeCore) PublishVersion(_ context.Context, r *connect.Request[corev1.PublishVersionRequest]) (*connect.Response[corev1.PublishVersionResponse], error) {
	if err := f.record("PublishVersion", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PublishVersionResponse{Template: testTemplate()}), nil
}

func (f *fakeCore) DeleteTemplate(_ context.Context, r *connect.Request[corev1.DeleteTemplateRequest]) (*connect.Response[corev1.DeleteTemplateResponse], error) {
	if err := f.record("DeleteTemplate", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteTemplateResponse{}), nil
}
