package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/template"
)

// TemplateUseCases is what the template handler needs (implemented by
// *template.Service).
type TemplateUseCases interface {
	// Upsert stores the next version of a template.
	Upsert(ctx context.Context, p model.Principal, in template.UpsertInput) (template.Saved, error)
	// Get returns a template with a version.
	Get(ctx context.Context, p model.Principal, id string, number int) (template.Detail, error)
	// List lists templates.
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.Template], error)
	// ListVersions lists the versions of a template.
	ListVersions(ctx context.Context, p model.Principal, id string, page model.PageRequest) (model.Page[model.TemplateVersion], error)
	// Preview renders a stored version.
	Preview(ctx context.Context, p model.Principal, in template.PreviewInput) (template.Preview, error)
	// Validate renders a source without storing it.
	Validate(ctx context.Context, p model.Principal, in template.ValidateInput) (template.Validated, error)
	// Publish makes a version the active one.
	Publish(ctx context.Context, p model.Principal, id string, number int, idempotencyKey string) (model.Template, error)
	// Delete deletes a template.
	Delete(ctx context.Context, p model.Principal, id, idempotencyKey string) error
}

// TemplateHandler implements corev1connect.TemplateServiceHandler.
type TemplateHandler struct {
	uc  TemplateUseCases
	log *slog.Logger
}

var _ corev1connect.TemplateServiceHandler = (*TemplateHandler)(nil)

// NewTemplateHandler returns the TemplateService handler (log may be nil).
func NewTemplateHandler(uc TemplateUseCases, log *slog.Logger) *TemplateHandler {
	return &TemplateHandler{uc: uc, log: orDiscard(log)}
}

// UpsertTemplate stores the next version of a template.
func (h *TemplateHandler) UpsertTemplate(ctx context.Context, req *connect.Request[corev1.UpsertTemplateRequest]) (*connect.Response[corev1.UpsertTemplateResponse], error) {
	const proc = corev1connect.TemplateServiceUpsertTemplateProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	in := req.Msg
	stream, err := streamFromProto(in.GetStream())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	saved, err := h.uc.Upsert(ctx, principal, template.UpsertInput{
		Slug: in.GetSlug(), Name: in.GetName(), Stream: stream,
		Source:         template.Source{Subject: in.GetSubject(), MJML: in.GetMjml(), HTML: in.GetHtml(), Text: in.GetText()},
		Publish:        in.GetPublish(),
		IdempotencyKey: in.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpsertTemplateResponse{
		Template: templateToProto(&saved.Template),
		Version:  templateVersionToProto(&saved.Version, true),
		Lint:     optionalContentReport(saved.Lint),
	}), nil
}

// GetTemplate returns a template with one version.
func (h *TemplateHandler) GetTemplate(ctx context.Context, req *connect.Request[corev1.GetTemplateRequest]) (*connect.Response[corev1.GetTemplateResponse], error) {
	const proc = corev1connect.TemplateServiceGetTemplateProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	detail, err := h.uc.Get(ctx, principal, req.Msg.GetTemplateId(), int(req.Msg.GetVersion()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.GetTemplateResponse{Template: templateToProto(&detail.Template)}
	if detail.Version != nil {
		out.Version = templateVersionToProto(detail.Version, true)
	}
	return connect.NewResponse(out), nil
}

// ListTemplates lists the organization's templates.
func (h *TemplateHandler) ListTemplates(ctx context.Context, req *connect.Request[corev1.ListTemplatesRequest]) (*connect.Response[corev1.ListTemplatesResponse], error) {
	const proc = corev1connect.TemplateServiceListTemplatesProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.List(ctx, principal, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	templates := make([]*corev1.Template, len(page.Items))
	for i := range page.Items {
		templates[i] = templateToProto(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListTemplatesResponse{Templates: templates, Page: identPageResponse(page.NextCursor)}), nil
}

// ListTemplateVersions lists the versions of a template without bodies.
func (h *TemplateHandler) ListTemplateVersions(ctx context.Context, req *connect.Request[corev1.ListTemplateVersionsRequest]) (*connect.Response[corev1.ListTemplateVersionsResponse], error) {
	const proc = corev1connect.TemplateServiceListTemplateVersionsProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListVersions(ctx, principal, req.Msg.GetTemplateId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	versions := make([]*corev1.TemplateVersion, len(page.Items))
	for i := range page.Items {
		versions[i] = templateVersionToProto(&page.Items[i], false)
	}
	return connect.NewResponse(&corev1.ListTemplateVersionsResponse{Versions: versions, Page: identPageResponse(page.NextCursor)}), nil
}

// PreviewTemplate renders a stored version.
func (h *TemplateHandler) PreviewTemplate(ctx context.Context, req *connect.Request[corev1.PreviewTemplateRequest]) (*connect.Response[corev1.PreviewTemplateResponse], error) {
	const proc = corev1connect.TemplateServicePreviewTemplateProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	preview, err := h.uc.Preview(ctx, principal, template.PreviewInput{
		TemplateID: req.Msg.GetTemplateId(), Version: int(req.Msg.GetVersion()), Variables: variablesFromProto(req.Msg.GetVariables()),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.PreviewTemplateResponse{Preview: templatePreviewToProto(&preview)}), nil
}

// ValidateTemplate renders a source without storing it.
func (h *TemplateHandler) ValidateTemplate(ctx context.Context, req *connect.Request[corev1.ValidateTemplateRequest]) (*connect.Response[corev1.ValidateTemplateResponse], error) {
	const proc = corev1connect.TemplateServiceValidateTemplateProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	in := req.Msg
	stream, err := streamFromProto(in.GetStream())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	validated, err := h.uc.Validate(ctx, principal, template.ValidateInput{
		Stream:    stream,
		Source:    template.Source{Subject: in.GetSubject(), MJML: in.GetMjml(), HTML: in.GetHtml(), Text: in.GetText()},
		Variables: variablesFromProto(in.GetVariables()),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ValidateTemplateResponse{Preview: templatePreviewToProto(&validated.Preview)}), nil
}

// PublishVersion makes a version the one sends use.
func (h *TemplateHandler) PublishVersion(ctx context.Context, req *connect.Request[corev1.PublishVersionRequest]) (*connect.Response[corev1.PublishVersionResponse], error) {
	const proc = corev1connect.TemplateServicePublishVersionProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	published, err := h.uc.Publish(ctx, principal, req.Msg.GetTemplateId(), int(req.Msg.GetVersion()), req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.PublishVersionResponse{Template: templateToProto(&published)}), nil
}

// DeleteTemplate deletes a template and its versions.
func (h *TemplateHandler) DeleteTemplate(ctx context.Context, req *connect.Request[corev1.DeleteTemplateRequest]) (*connect.Response[corev1.DeleteTemplateResponse], error) {
	const proc = corev1connect.TemplateServiceDeleteTemplateProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeTemplateWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.Delete(ctx, principal, req.Msg.GetTemplateId(), req.Msg.GetIdempotencyKey()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteTemplateResponse{}), nil
}

// variablesFromProto turns the variables of a request into plain values.
func variablesFromProto(variables *structpb.Struct) map[string]any {
	if variables == nil {
		return nil
	}
	return variables.AsMap()
}

func templateToProto(tpl *model.Template) *corev1.Template {
	return &corev1.Template{
		Id: string(tpl.ID), Slug: tpl.Slug, Name: tpl.Name, Stream: streamToProto(tpl.Stream),
		ActiveVersion: int32(min(max(tpl.ActiveVersion, 0), 1<<30)),
		CreatedAt:     timestamppb.New(tpl.CreatedAt),
	}
}

// templateVersionToProto converts a version; withBodies false leaves the
// sources out (version lists).
func templateVersionToProto(version *model.TemplateVersion, withBodies bool) *corev1.TemplateVersion {
	out := &corev1.TemplateVersion{
		Id: string(version.ID), Number: int32(min(max(version.Number, 0), 1<<30)),
		Subject: version.Subject, RequiredVariables: version.RequiredVars, CreatedAt: timestamppb.New(version.CreatedAt),
	}
	if withBodies {
		out.Mjml, out.Html, out.Text = version.MJMLSource, version.HTML, version.PlainText
	}
	return out
}

func templatePreviewToProto(preview *template.Preview) *corev1.TemplatePreview {
	return &corev1.TemplatePreview{
		Subject: preview.Rendered.Subject, Html: preview.Rendered.HTML, Text: preview.Rendered.Text,
		RequiredVariables: preview.RequiredVars, MissingVariables: preview.MissingVars,
		Lint: optionalContentReport(preview.Lint),
	}
}
