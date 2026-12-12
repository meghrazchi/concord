package rpc

import (
	"context"
	"io"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/mailscan"
	"github.com/meghrazchi/concord/internal/core/model"
)

// MailScanUseCases is what the scan handler needs (implemented by
// *mailscan.Service).
type MailScanUseCases interface {
	ScanMessage(ctx context.Context, principal model.Principal, body io.Reader) (mailscan.Result, error)
}

// mailScanHandler implements corev1connect.MailScanServiceHandler.
type mailScanHandler struct {
	uc  MailScanUseCases
	log *slog.Logger
}

// NewMailScanHandler returns the MailScanService handler (log may be nil).
// Mount puts it behind the authentication interceptor; the use case checks
// that the principal is a mailbox app password.
func NewMailScanHandler(uc MailScanUseCases, log *slog.Logger) corev1connect.MailScanServiceHandler {
	return &mailScanHandler{uc: uc, log: orDiscard(log)}
}

// scanFrames adapts a ScanMessage stream to frameStream: every frame is a
// chunk.
type scanFrames struct {
	*connect.ClientStream[corev1.ScanMessageRequest]
}

func (f scanFrames) Chunk() ([]byte, bool) { return f.Msg().GetChunk(), false }

var scanVerdicts = map[mailscan.Verdict]corev1.ScanVerdict{
	mailscan.VerdictClean:       corev1.ScanVerdict_SCAN_VERDICT_CLEAN,
	mailscan.VerdictInfected:    corev1.ScanVerdict_SCAN_VERDICT_INFECTED,
	mailscan.VerdictUnavailable: corev1.ScanVerdict_SCAN_VERDICT_UNAVAILABLE,
}

// ScanMessage implements corev1connect.MailScanServiceHandler.
func (h *mailScanHandler) ScanMessage(ctx context.Context, stream *connect.ClientStream[corev1.ScanMessageRequest]) (*connect.Response[corev1.ScanMessageResponse], error) {
	const proc = corev1connect.MailScanServiceScanMessageProcedure
	principal, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	result, err := h.uc.ScanMessage(ctx, principal, &chunkReader{stream: scanFrames{stream}})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ScanMessageResponse{Verdict: scanVerdicts[result.Verdict], Signature: result.Signature}), nil
}
