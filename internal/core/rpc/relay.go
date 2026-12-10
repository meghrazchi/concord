package rpc

import (
	"context"
	"io"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
)

// RelayService is the service principal name of the mailbox relay of
// concord-smtp (CONCORD_RELAY_TOKEN). It is not the credential that
// authenticates submission on ports 465 and 587.
const RelayService = "concord-smtp-relay"

// RelayUseCases is what the relay handler needs (implemented by
// *message.Service).
type RelayUseCases interface {
	RelayMessage(ctx context.Context, env message.RelayEnvelope, body io.Reader) (message.Result, error)
}

// relayHandler implements corev1connect.MailboxRelayServiceHandler.
type relayHandler struct {
	svc RelayUseCases
	log *slog.Logger
}

// NewRelayHandler returns the MailboxRelayService handler. Mount puts it
// behind the service interceptor over its own authenticator, and the handler
// checks the caller is the relay principal.
func NewRelayHandler(svc RelayUseCases, log *slog.Logger) corev1connect.MailboxRelayServiceHandler {
	return &relayHandler{svc: svc, log: orDiscard(log)}
}

// relayFrames adapts a RelayMessage stream to frameStream.
type relayFrames struct {
	*connect.ClientStream[corev1.RelayMessageRequest]
}

func (f relayFrames) Chunk() ([]byte, bool) {
	frame := f.Msg()
	return frame.GetChunk(), frame.GetEnvelope() != nil
}

// RelayMessage implements corev1connect.MailboxRelayServiceHandler.
func (h *relayHandler) RelayMessage(ctx context.Context, stream *connect.ClientStream[corev1.RelayMessageRequest]) (*connect.Response[corev1.RelayMessageResponse], error) {
	const proc = corev1connect.MailboxRelayServiceRelayMessageProcedure
	if svc, err := RequireServicePrincipal(ctx); err != nil || svc.Name != RelayService {
		return nil, identFail(ctx, h.log, proc, model.ErrPermissionDenied)
	}
	if !stream.Receive() {
		err := stream.Err()
		if err == nil {
			err = model.Invalid("envelope", "the first frame must be the envelope")
		}
		return nil, identFail(ctx, h.log, proc, err)
	}
	env := stream.Msg().GetEnvelope()
	if env == nil {
		return nil, identFail(ctx, h.log, proc, model.Invalid("envelope", "the first frame must be the envelope"))
	}
	res, err := h.svc.RelayMessage(ctx, message.RelayEnvelope{
		MailFrom: env.GetMailFrom(), RcptTo: env.GetRcptTo(), IdempotencyKey: env.GetIdempotencyKey(),
	}, &chunkReader{stream: relayFrames{stream}})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RelayMessageResponse{
		MessageId: string(res.MessageID), Recipients: resultsToProto(res.Recipients),
	}), nil
}
