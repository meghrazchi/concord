package rpc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// MaxSubmitChunk is the largest chunk frame SubmitMessage accepts.
const MaxSubmitChunk = 1 << 20

// messageHandler implements corev1connect.MessageServiceHandler on top of
// the message use cases.
type messageHandler struct {
	svc    *message.Service
	logger *slog.Logger
}

// NewMessageHandler returns the MessageService handler. The authentication
// interceptor must run in front of it (Mount does this).
func NewMessageHandler(svc *message.Service, logger *slog.Logger) corev1connect.MessageServiceHandler {
	return &messageHandler{svc: svc, logger: logger}
}

// fail logs infrastructure failures (never message content) and maps err.
func (h *messageHandler) fail(ctx context.Context, rpcName string, err error) error {
	cerr := ToConnect(err)
	if r, _, _ := reason.FromError(cerr); r == reason.Internal || r == reason.Unavailable {
		h.logger.WarnContext(ctx, "rpc failed", "rpc", rpcName, "reason", string(r), "error", err)
	}
	return cerr
}

func streamFromProto(s corev1.Stream) (model.Stream, error) {
	switch s {
	case corev1.Stream_STREAM_UNSPECIFIED:
		return model.StreamAll, nil
	case corev1.Stream_STREAM_TRANSACTIONAL:
		return model.StreamTransactional, nil
	case corev1.Stream_STREAM_MARKETING:
		return model.StreamMarketing, nil
	default:
		return "", model.Invalid("stream", "unknown stream")
	}
}

func streamToProto(s model.Stream) corev1.Stream {
	switch s {
	case model.StreamTransactional:
		return corev1.Stream_STREAM_TRANSACTIONAL
	case model.StreamMarketing:
		return corev1.Stream_STREAM_MARKETING
	default:
		return corev1.Stream_STREAM_UNSPECIFIED
	}
}

var statusToProto = map[model.RecipientStatus]corev1.RecipientStatus{
	model.RecipientQueued:     corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED,
	model.RecipientSent:       corev1.RecipientStatus_RECIPIENT_STATUS_SENT,
	model.RecipientDelivered:  corev1.RecipientStatus_RECIPIENT_STATUS_DELIVERED,
	model.RecipientDeferred:   corev1.RecipientStatus_RECIPIENT_STATUS_DEFERRED,
	model.RecipientBounced:    corev1.RecipientStatus_RECIPIENT_STATUS_BOUNCED,
	model.RecipientComplained: corev1.RecipientStatus_RECIPIENT_STATUS_COMPLAINED,
	model.RecipientSuppressed: corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED,
	model.RecipientRejected:   corev1.RecipientStatus_RECIPIENT_STATUS_REJECTED,
}

// typeToProto maps recipient types. model.RecipientEnvelope (raw SMTP
// submissions) has no proto value yet and is returned as
// RECIPIENT_TYPE_UNSPECIFIED until the proto gains RECIPIENT_TYPE_ENVELOPE.
var typeToProto = map[model.RecipientType]corev1.RecipientType{
	model.RecipientTo:  corev1.RecipientType_RECIPIENT_TYPE_TO,
	model.RecipientCc:  corev1.RecipientType_RECIPIENT_TYPE_CC,
	model.RecipientBcc: corev1.RecipientType_RECIPIENT_TYPE_BCC,
}

var eventToProto = map[model.EventType]corev1.EventType{
	model.EventQueued:       corev1.EventType_EVENT_TYPE_QUEUED,
	model.EventSent:         corev1.EventType_EVENT_TYPE_SENT,
	model.EventDelivered:    corev1.EventType_EVENT_TYPE_DELIVERED,
	model.EventDeferred:     corev1.EventType_EVENT_TYPE_DEFERRED,
	model.EventBounced:      corev1.EventType_EVENT_TYPE_BOUNCED,
	model.EventComplained:   corev1.EventType_EVENT_TYPE_COMPLAINED,
	model.EventUnsubscribed: corev1.EventType_EVENT_TYPE_UNSUBSCRIBED,
	model.EventOpened:       corev1.EventType_EVENT_TYPE_OPENED,
	model.EventClicked:      corev1.EventType_EVENT_TYPE_CLICKED,
	model.EventRejected:     corev1.EventType_EVENT_TYPE_REJECTED,
	model.EventSuppressed:   corev1.EventType_EVENT_TYPE_SUPPRESSED,
}

// optionalTime converts t, leaving zero times unset.
func optionalTime(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func resultsToProto(res []message.RecipientResult) []*corev1.RecipientResult {
	out := make([]*corev1.RecipientResult, len(res))
	for i, r := range res {
		out[i] = &corev1.RecipientResult{Email: r.Email, Status: statusToProto[r.Status], Reason: string(r.Reason)}
	}
	return out
}

// SendMessage implements corev1connect.MessageServiceHandler.
func (h *messageHandler) SendMessage(ctx context.Context, req *connect.Request[corev1.SendMessageRequest]) (*connect.Response[corev1.SendMessageResponse], error) {
	in := req.Msg
	stream, err := streamFromProto(in.GetStream())
	if err != nil {
		return nil, h.fail(ctx, "SendMessage", err)
	}
	headers := make([]message.Header, len(in.GetHeaders()))
	for i, hd := range in.GetHeaders() {
		headers[i] = message.Header{Name: hd.GetName(), Value: hd.GetValue()}
	}
	res, err := h.svc.SendMessage(ctx, &message.SendRequest{
		From: in.GetFrom(), To: in.GetTo(), Cc: in.GetCc(), Bcc: in.GetBcc(), Subject: in.GetSubject(),
		Text: in.GetText(), HTML: in.GetHtml(), Headers: headers, Tags: in.GetTags(),
		IdempotencyKey: in.GetIdempotencyKey(), Stream: stream, Tracking: in.Tracking,
		TemplateSlug: in.GetTemplateSlug(), Variables: in.GetVariables().AsMap(),
	})
	if err != nil {
		return nil, h.fail(ctx, "SendMessage", err)
	}
	return connect.NewResponse(&corev1.SendMessageResponse{
		MessageId: string(res.MessageID), Recipients: resultsToProto(res.Recipients),
	}), nil
}

// frameStream is a client stream of message frames (SubmitMessage and
// RelayMessage share the framing).
type frameStream interface {
	// Receive advances to the next frame and reports whether there is one.
	Receive() bool
	// Err returns the error that ended the stream, nil at its clean end.
	Err() error
	// Chunk returns the message bytes of the current frame, and whether the
	// frame is an envelope (only the first frame may be).
	Chunk() (chunk []byte, isEnvelope bool)
}

// submitFrames adapts a SubmitMessage stream to frameStream.
type submitFrames struct {
	*connect.ClientStream[corev1.SubmitMessageRequest]
}

func (f submitFrames) Chunk() ([]byte, bool) {
	frame := f.Msg()
	return frame.GetChunk(), frame.GetEnvelope() != nil
}

// chunkReader adapts the frames after the envelope to an io.Reader.
type chunkReader struct {
	stream frameStream
	buf    []byte
	err    error
}

var errChunkTooLarge = errors.New("chunk frame larger than 1 MiB")

func (r *chunkReader) Read(buffer []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if !r.stream.Receive() {
			r.err = io.EOF
			if err := r.stream.Err(); err != nil {
				r.err = err
			}
			continue
		}
		chunk, isEnvelope := r.stream.Chunk()
		if isEnvelope {
			r.err = model.Invalid("frame", "only the first frame may carry the envelope")
			continue
		}
		if len(chunk) > MaxSubmitChunk {
			r.err = model.Invalid("chunk", errChunkTooLarge.Error())
			continue
		}
		r.buf = chunk
	}
	n := copy(buffer, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// SubmitMessage implements corev1connect.MessageServiceHandler.
func (h *messageHandler) SubmitMessage(ctx context.Context, stream *connect.ClientStream[corev1.SubmitMessageRequest]) (*connect.Response[corev1.SubmitMessageResponse], error) {
	if !stream.Receive() {
		err := stream.Err()
		if err == nil {
			err = model.Invalid("envelope", "the first frame must be the envelope")
		}
		return nil, h.fail(ctx, "SubmitMessage", err)
	}
	env := stream.Msg().GetEnvelope()
	if env == nil {
		return nil, h.fail(ctx, "SubmitMessage", model.Invalid("envelope", "the first frame must be the envelope"))
	}
	s, err := streamFromProto(env.GetStream())
	if err != nil {
		return nil, h.fail(ctx, "SubmitMessage", err)
	}
	res, err := h.svc.SubmitMessage(ctx, message.Envelope{
		MailFrom: env.GetMailFrom(), RcptTo: env.GetRcptTo(), Stream: s, IdempotencyKey: env.GetIdempotencyKey(),
	}, &chunkReader{stream: submitFrames{stream}})
	if err != nil {
		return nil, h.fail(ctx, "SubmitMessage", err)
	}
	return connect.NewResponse(&corev1.SubmitMessageResponse{
		MessageId: string(res.MessageID), Recipients: resultsToProto(res.Recipients),
	}), nil
}

// GetMessage implements corev1connect.MessageServiceHandler.
func (h *messageHandler) GetMessage(ctx context.Context, req *connect.Request[corev1.GetMessageRequest]) (*connect.Response[corev1.GetMessageResponse], error) {
	fetched, err := h.svc.GetMessage(ctx, req.Msg.GetMessageId())
	if err != nil {
		return nil, h.fail(ctx, "GetMessage", err)
	}
	rcpts := make([]*corev1.Recipient, len(fetched.Recipients))
	for i, r := range fetched.Recipients {
		rcpts[i] = &corev1.Recipient{
			Email: r.Email, Type: typeToProto[r.Type], Status: statusToProto[r.Status],
			LastSmtpCode:  uint32(max(r.LastSMTPCode, 0)), //nolint:gosec // G115: clamped to >= 0, SMTP codes are 3 digits
			LastEventTime: optionalTime(r.LastEventAt),
		}
	}
	return connect.NewResponse(&corev1.GetMessageResponse{Message: &corev1.Message{
		Id: string(fetched.ID), Stream: streamToProto(fetched.Stream), From: fetched.From, Recipients: rcpts,
		Tags: fetched.Tags, SizeBytes: fetched.SizeBytes, CreateTime: timestamppb.New(fetched.CreatedAt),
	}}), nil
}

// ListMessageEvents implements corev1connect.MessageServiceHandler.
func (h *messageHandler) ListMessageEvents(ctx context.Context, req *connect.Request[corev1.ListMessageEventsRequest]) (*connect.Response[corev1.ListMessageEventsResponse], error) {
	page, err := h.svc.ListMessageEvents(ctx, req.Msg.GetMessageId(), model.PageRequest{
		Size: int(req.Msg.GetPage().GetPageSize()), Cursor: req.Msg.GetPage().GetPageToken(),
	})
	if err != nil {
		return nil, h.fail(ctx, "ListMessageEvents", err)
	}
	events := make([]*corev1.MessageEvent, len(page.Items))
	for i := range page.Items {
		e := &page.Items[i]
		events[i] = &corev1.MessageEvent{
			Id: string(e.ID), MessageId: string(e.MessageID), Type: eventToProto[e.Type], Recipient: e.Recipient,
			SmtpCode:  uint32(max(e.SMTPCode, 0)), //nolint:gosec // G115: clamped to >= 0, SMTP codes are 3 digits
			Detail:    e.Detail,
			OccurTime: timestamppb.New(e.OccurredAt),
		}
	}
	return connect.NewResponse(&corev1.ListMessageEventsResponse{
		Events: events, Page: &corev1.PageResponse{NextPageToken: page.NextCursor},
	}), nil
}

var verdictToProto = map[policy.Verdict]corev1.ContentVerdict{
	policy.VerdictPass:        corev1.ContentVerdict_CONTENT_VERDICT_PASS,
	policy.VerdictWarn:        corev1.ContentVerdict_CONTENT_VERDICT_WARN,
	policy.VerdictReject:      corev1.ContentVerdict_CONTENT_VERDICT_REJECT,
	policy.VerdictUnavailable: corev1.ContentVerdict_CONTENT_VERDICT_UNAVAILABLE,
}

// LintMessage implements corev1connect.MessageServiceHandler.
func (h *messageHandler) LintMessage(ctx context.Context, req *connect.Request[corev1.LintMessageRequest]) (*connect.Response[corev1.LintMessageResponse], error) {
	in := req.Msg
	stream, err := streamFromProto(in.GetStream())
	if err != nil {
		return nil, h.fail(ctx, "LintMessage", err)
	}
	headers := make([]message.Header, len(in.GetHeaders()))
	for i, hd := range in.GetHeaders() {
		headers[i] = message.Header{Name: hd.GetName(), Value: hd.GetValue()}
	}
	rep, err := h.svc.LintMessage(ctx, &message.LintRequest{
		From: in.GetFrom(), To: in.GetTo(), Cc: in.GetCc(), Subject: in.GetSubject(), Text: in.GetText(),
		HTML: in.GetHtml(), Headers: headers, Stream: stream,
	})
	if err != nil {
		return nil, h.fail(ctx, "LintMessage", err)
	}
	return connect.NewResponse(contentReportToProto(&rep)), nil
}

// optionalContentReport converts a content verdict that may be absent.
func optionalContentReport(rep *policy.ContentReport) *corev1.LintMessageResponse {
	if rep == nil {
		return nil
	}
	return contentReportToProto(rep)
}

// contentReportToProto converts a content verdict to its wire form.
func contentReportToProto(rep *policy.ContentReport) *corev1.LintMessageResponse {
	out := &corev1.LintMessageResponse{
		Score: rep.Score, Verdict: verdictToProto[rep.Verdict], WarnScore: rep.WarnScore, RejectScore: rep.RejectScore,
		Findings: make([]*corev1.ContentFinding, len(rep.Findings)),
	}
	for i, f := range rep.Findings {
		out.Findings[i] = &corev1.ContentFinding{
			Rule: string(f.Code), Weight: f.Weight, Summary: f.Summary, Fix: f.Fix,
			Count: uint32(min(max(f.Count, 0), math.MaxUint32)),
		}
	}
	if s := rep.Spam; s != nil {
		out.Spam = &corev1.SpamScore{
			Verdict: verdictToProto[s.Verdict], Score: s.Score, WarnScore: s.WarnScore, RejectScore: s.RejectScore,
			Symbols: s.Symbols,
		}
	}
	return out
}
