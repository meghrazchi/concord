package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/suppression"
)

// SuppressionUseCases is what the suppression handler needs (implemented by
// *suppression.Service).
type SuppressionUseCases interface {
	// Check reports whether an address is suppressed.
	Check(ctx context.Context, p model.Principal, email string, stream model.Stream) (model.Suppression, bool, error)
	// Add suppresses an address.
	Add(ctx context.Context, p model.Principal, in suppression.AddInput) (model.Suppression, error)
	// Remove deletes an entry.
	Remove(ctx context.Context, p model.Principal, in suppression.RemoveInput) error
	// List lists entries.
	List(ctx context.Context, p model.Principal, filter model.SuppressionFilter, page model.PageRequest) (model.Page[model.Suppression], error)
}

// SuppressionHandler implements corev1connect.SuppressionServiceHandler.
type SuppressionHandler struct {
	uc  SuppressionUseCases
	log *slog.Logger
}

var _ corev1connect.SuppressionServiceHandler = (*SuppressionHandler)(nil)

// NewSuppressionHandler returns the SuppressionService handler (log may be
// nil).
func NewSuppressionHandler(uc SuppressionUseCases, log *slog.Logger) *SuppressionHandler {
	return &SuppressionHandler{uc: uc, log: orDiscard(log)}
}

// CheckSuppression reports whether an address is suppressed for a stream.
func (h *SuppressionHandler) CheckSuppression(ctx context.Context, req *connect.Request[corev1.CheckSuppressionRequest]) (*connect.Response[corev1.CheckSuppressionResponse], error) {
	const proc = corev1connect.SuppressionServiceCheckSuppressionProcedure
	p, err := RequirePrincipal(ctx, model.ScopeSuppressionRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	s, ok, err := h.uc.Check(ctx, p, req.Msg.GetEmail(), identStreamFromProto(req.Msg.GetStream()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.CheckSuppressionResponse{Suppressed: ok}
	if ok {
		out.Suppression = identSuppression(&s)
	}
	return connect.NewResponse(out), nil
}

// AddSuppression suppresses an address.
func (h *SuppressionHandler) AddSuppression(ctx context.Context, req *connect.Request[corev1.AddSuppressionRequest]) (*connect.Response[corev1.AddSuppressionResponse], error) {
	const proc = corev1connect.SuppressionServiceAddSuppressionProcedure
	p, err := RequirePrincipal(ctx, model.ScopeSuppressionWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m := req.Msg
	s, err := h.uc.Add(ctx, p, suppression.AddInput{
		Email: m.GetEmail(), Reason: identReasonFromProto(m.GetReason()), Stream: identStreamFromProto(m.GetStream()),
		Detail: m.GetDetail(), IdempotencyKey: m.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.AddSuppressionResponse{Suppression: identSuppression(&s)}), nil
}

// RemoveSuppression removes an entry.
func (h *SuppressionHandler) RemoveSuppression(ctx context.Context, req *connect.Request[corev1.RemoveSuppressionRequest]) (*connect.Response[corev1.RemoveSuppressionResponse], error) {
	const proc = corev1connect.SuppressionServiceRemoveSuppressionProcedure
	p, err := RequirePrincipal(ctx, model.ScopeSuppressionWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m := req.Msg
	err = h.uc.Remove(ctx, p, suppression.RemoveInput{
		Email: m.GetEmail(), Stream: identStreamFromProto(m.GetStream()), IdempotencyKey: m.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RemoveSuppressionResponse{}), nil
}

// ListSuppressions lists entries, optionally of one reason. The request has
// no email or stream filter (a proto addition is pending), so the REST
// adapter serves GET /v1/suppressions?email= through CheckSuppression and
// filters ?stream= on the page it receives.
func (h *SuppressionHandler) ListSuppressions(ctx context.Context, req *connect.Request[corev1.ListSuppressionsRequest]) (*connect.Response[corev1.ListSuppressionsResponse], error) {
	const proc = corev1connect.SuppressionServiceListSuppressionsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeSuppressionRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	filter := model.SuppressionFilter{Reason: identReasonFromProto(req.Msg.GetReason())}
	page, err := h.uc.List(ctx, p, filter, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.Suppression, len(page.Items))
	for i := range page.Items {
		out[i] = identSuppression(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListSuppressionsResponse{Suppressions: out, Page: identPageResponse(page.NextCursor)}), nil
}
