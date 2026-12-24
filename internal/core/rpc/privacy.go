package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
)

// PrivacyUseCases is what the privacy handler needs (implemented by
// *privacy.Service).
type PrivacyUseCases interface {
	Create(ctx context.Context, p model.Principal, subject model.ExportSubject) (model.PrivacyExport, error)
	Get(ctx context.Context, p model.Principal, id string) (model.PrivacyExport, error)
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.PrivacyExport], error)
	Download(ctx context.Context, p model.Principal, id string) (model.PrivacyExport, []byte, error)
}

// PrivacyHandler implements corev1connect.PrivacyServiceHandler. Scopes are
// checked by the use case, because a console user may export their own data
// without any.
type PrivacyHandler struct {
	uc  PrivacyUseCases
	log *slog.Logger
}

var _ corev1connect.PrivacyServiceHandler = (*PrivacyHandler)(nil)

// NewPrivacyHandler returns the PrivacyService handler (log may be nil).
func NewPrivacyHandler(uc PrivacyUseCases, log *slog.Logger) *PrivacyHandler {
	return &PrivacyHandler{uc: uc, log: orDiscard(log)}
}

func toPrivacyExport(e *model.PrivacyExport) *corev1.PrivacyExport {
	return &corev1.PrivacyExport{
		Id: string(e.ID), Subject: string(e.Subject), Status: string(e.Status), SizeBytes: e.SizeBytes,
		FailureCode: e.FailureCode, CreateTime: identTimestamp(e.CreatedAt), CompleteTime: identTimestamp(e.CompletedAt),
		ExpireTime: identTimestamp(e.ExpiresAt),
	}
}

// CreateExport queues an export.
func (h *PrivacyHandler) CreateExport(ctx context.Context, req *connect.Request[corev1.CreateExportRequest]) (*connect.Response[corev1.CreateExportResponse], error) {
	const proc = corev1connect.PrivacyServiceCreateExportProcedure
	p, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	export, err := h.uc.Create(ctx, p, model.ExportSubject(req.Msg.GetSubject()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateExportResponse{Export: toPrivacyExport(&export)}), nil
}

// GetExport returns one export.
func (h *PrivacyHandler) GetExport(ctx context.Context, req *connect.Request[corev1.GetExportRequest]) (*connect.Response[corev1.GetExportResponse], error) {
	const proc = corev1connect.PrivacyServiceGetExportProcedure
	p, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	export, err := h.uc.Get(ctx, p, req.Msg.GetExportId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetExportResponse{Export: toPrivacyExport(&export)}), nil
}

// ListExports lists the exports the caller may see.
func (h *PrivacyHandler) ListExports(ctx context.Context, req *connect.Request[corev1.ListExportsRequest]) (*connect.Response[corev1.ListExportsResponse], error) {
	const proc = corev1connect.PrivacyServiceListExportsProcedure
	p, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	exports, err := h.uc.List(ctx, p, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.PrivacyExport, len(exports.Items))
	for i := range exports.Items {
		out[i] = toPrivacyExport(&exports.Items[i])
	}
	return connect.NewResponse(&corev1.ListExportsResponse{Exports: out, Page: identPageResponse(exports.NextCursor)}), nil
}

// DownloadExport returns the archive of a completed export.
func (h *PrivacyHandler) DownloadExport(ctx context.Context, req *connect.Request[corev1.DownloadExportRequest]) (*connect.Response[corev1.DownloadExportResponse], error) {
	const proc = corev1connect.PrivacyServiceDownloadExportProcedure
	p, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	export, content, err := h.uc.Download(ctx, p, req.Msg.GetExportId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DownloadExportResponse{
		Content: content, FileName: "concord-" + string(export.Subject) + "-" + string(export.ID) + ".zip",
	}), nil
}
