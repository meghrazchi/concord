package rpc_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/policy/policytest"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/scan/noop"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	orgA model.OrgID = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	orgB model.OrgID = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
)

var fixedNow = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type brokenBlobs struct{ ports.BlobStore }

func (brokenBlobs) Put(context.Context, model.OrgID, string, io.Reader, int64) (int64, error) {
	return 0, errors.New("object store down")
}

// principals maps test bearer tokens to principals; the real authentication
// interceptor is mounted by rpc.Mount.
var principals = map[string]model.Principal{
	"a": {
		OrgID: orgA, CredentialID: "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Kind: model.CredentialLive,
		Scopes: []model.Scope{model.ScopeSendTx, model.ScopeSendMkt, model.ScopeSendRead},
	},
	"b": {
		OrgID: orgB, CredentialID: "key_01JE5Z3W3Q8V7K2N4M6P8R0T2B", Kind: model.CredentialLive,
		Scopes: []model.Scope{model.ScopeSendTx, model.ScopeSendRead},
	},
}

func withPrincipal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if p, ok := principals[token]; ok {
			r = r.WithContext(rpc.WithPrincipal(r.Context(), p))
		}
		next.ServeHTTP(w, r)
	})
}

func newClient(t *testing.T, blobs ports.BlobStore) (corev1connect.MessageServiceClient, *syncBuffer) {
	t.Helper()
	store := memory.New()
	clk := clock.NewManual(fixedNow)
	ctx := t.Context()
	orgs := []model.Organization{
		{ID: orgA, Slug: "acme", TrustTier: model.TrustVerified, DailySendQuota: 100, CreatedAt: fixedNow},
		{ID: orgB, Slug: "globex", TrustTier: model.TrustVerified, DailySendQuota: 100, CreatedAt: fixedNow},
	}
	for i := range orgs {
		require.NoError(t, store.CreateOrganization(ctx, orgs[i]))
	}
	require.NoError(t, store.CreateDomain(ctx, orgA, model.Domain{
		ID: "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A", OrgID: orgA, Name: "acme.com", Status: model.DomainActive, CreatedAt: fixedNow,
	}))
	engine, err := policy.New(policy.Deps{
		Organizations: store, Domains: store, Suppressions: store, Limiter: ratememory.New(clk), Scanner: noop.New(),
		Reputation: policytest.Reputation{}, Warmup: policytest.Warmup{},
	}, policy.Config{}, clk)
	require.NoError(t, err)
	if blobs == nil {
		blobs = blobmemory.New()
	}
	svc, err := message.NewService(message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: store, Idempotency: store, Transactor: store, Blobs: blobs,
		Policy: engine, IDs: idgen.New(clk), Clock: clk, MaxMessageBytes: 4 << 20,
		Logger: slog.New(slog.DiscardHandler), Lint: engine,
	})
	require.NoError(t, err)
	logs := &syncBuffer{}
	path, h := corev1connect.NewMessageServiceHandler(rpc.NewMessageHandler(svc, slog.New(slog.NewJSONHandler(logs, nil))))
	mux := http.NewServeMux()
	mux.Handle(path, withPrincipal(h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewMessageServiceClient(srv.Client(), srv.URL), logs
}

func authed[T any](msg *T, token string) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set("Authorization", "Bearer "+token)
	return req
}

func requireReason(t *testing.T, err error, want reason.Reason) {
	t.Helper()
	require.Error(t, err)
	got, _, ok := reason.FromError(err)
	require.True(t, ok)
	assert.Equal(t, want, got, "error: %v", err)
}

func sendRequest() *corev1.SendMessageRequest {
	return &corev1.SendMessageRequest{
		From: "billing@acme.com", To: []string{"ana@example.org"}, Bcc: []string{"audit@example.org"},
		Subject: "Secret subject", Text: "hello", Tags: []string{"receipt"}, IdempotencyKey: "k1",
		Headers: []*corev1.Header{{Name: "X-Ref", Value: "1"}},
	}
}

func TestSendGetAndList(t *testing.T) {
	t.Parallel()
	client, _ := newClient(t, nil)
	ctx := t.Context()
	res, err := client.SendMessage(ctx, authed(sendRequest(), "a"))
	require.NoError(t, err)
	id := res.Msg.GetMessageId()
	require.Len(t, res.Msg.GetRecipients(), 2)
	assert.Equal(t, corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED, res.Msg.GetRecipients()[0].GetStatus())
	assert.Empty(t, res.Msg.GetRecipients()[0].GetReason())

	got, err := client.GetMessage(ctx, authed(&corev1.GetMessageRequest{MessageId: id}, "a"))
	require.NoError(t, err)
	m := got.Msg.GetMessage()
	assert.Equal(t, id, m.GetId())
	assert.Equal(t, corev1.Stream_STREAM_TRANSACTIONAL, m.GetStream())
	assert.Equal(t, "billing@acme.com", m.GetFrom())
	assert.Equal(t, []string{"receipt"}, m.GetTags())
	assert.Positive(t, m.GetSizeBytes())
	assert.Equal(t, fixedNow, m.GetCreateTime().AsTime())
	assert.Equal(t, corev1.RecipientType_RECIPIENT_TYPE_BCC, m.GetRecipients()[1].GetType())
	assert.Equal(t, fixedNow, m.GetRecipients()[0].GetLastEventTime().AsTime())

	events, err := client.ListMessageEvents(ctx, authed(&corev1.ListMessageEventsRequest{
		MessageId: id, Page: &corev1.PageRequest{PageSize: 1},
	}, "a"))
	require.NoError(t, err)
	require.Len(t, events.Msg.GetEvents(), 1)
	assert.Equal(t, corev1.EventType_EVENT_TYPE_QUEUED, events.Msg.GetEvents()[0].GetType())
	assert.NotEmpty(t, events.Msg.GetPage().GetNextPageToken())

	_, err = client.GetMessage(ctx, authed(&corev1.GetMessageRequest{MessageId: id}, "b"))
	requireReason(t, err, reason.NotFound)
	_, err = client.ListMessageEvents(ctx, authed(&corev1.ListMessageEventsRequest{MessageId: id}, "b"))
	requireReason(t, err, reason.NotFound)
}

func TestSendErrors(t *testing.T) {
	t.Parallel()
	client, logs := newClient(t, nil)
	ctx := t.Context()

	_, err := client.SendMessage(ctx, connect.NewRequest(sendRequest()))
	requireReason(t, err, reason.Unauthenticated)

	mkt := sendRequest()
	mkt.Stream = corev1.Stream_STREAM_MARKETING
	_, err = client.SendMessage(ctx, authed(mkt, "a"))
	requireReason(t, err, reason.ComplianceMissing)

	bad := sendRequest()
	bad.Stream = corev1.Stream(42)
	_, err = client.SendMessage(ctx, authed(bad, "a"))
	requireReason(t, err, reason.InvalidArgument)

	inj := sendRequest()
	inj.Subject = "x\r\nBcc: victim@example.org"
	_, err = client.SendMessage(ctx, authed(inj, "a"))
	requireReason(t, err, reason.InvalidArgument)
	_, meta, _ := reason.FromError(err)
	assert.Equal(t, "subject", meta["field"])
	assert.Empty(t, logs.String(), "client errors are not logged")
}

func TestInternalErrorsAreLoggedWithoutContent(t *testing.T) {
	t.Parallel()
	c, logs := newClient(t, brokenBlobs{})
	_, err := c.SendMessage(t.Context(), authed(sendRequest(), "a"))
	requireReason(t, err, reason.Internal)
	var cerr *connect.Error
	require.ErrorAs(t, err, &cerr)
	assert.NotContains(t, cerr.Message(), "object store")
	out := logs.String()
	assert.Contains(t, out, "SendMessage")
	assert.NotContains(t, out, "Secret subject")
	assert.NotContains(t, out, "ana@example.org")
}

const raw = "From: billing@acme.com\r\nSubject: hi\r\nMessage-ID: <x@acme.com>\r\nDate: Sat, 05 Dec 2026 09:59:00 +0000\r\n\r\nline one\r\nline two\r\n"

func submit(t *testing.T, c corev1connect.MessageServiceClient, token string, frames ...*corev1.SubmitMessageRequest) (*connect.Response[corev1.SubmitMessageResponse], error) {
	t.Helper()
	stream := c.SubmitMessage(t.Context())
	if token != "" {
		stream.RequestHeader().Set("Authorization", "Bearer "+token)
	}
	for _, f := range frames {
		if err := stream.Send(f); err != nil {
			break
		}
	}
	return stream.CloseAndReceive()
}

func env(stream corev1.Stream) *corev1.SubmitMessageRequest {
	return &corev1.SubmitMessageRequest{Frame: &corev1.SubmitMessageRequest_Envelope{Envelope: &corev1.SubmitEnvelope{
		MailFrom: "billing@acme.com", RcptTo: []string{"ana@example.org"}, IdempotencyKey: "<1@acme.com>", Stream: stream,
	}}}
}

func chunk(s string) *corev1.SubmitMessageRequest {
	return &corev1.SubmitMessageRequest{Frame: &corev1.SubmitMessageRequest_Chunk{Chunk: []byte(s)}}
}

func TestSubmitMessage(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t, nil)
	res, err := submit(t, c, "a", env(corev1.Stream_STREAM_TRANSACTIONAL), chunk(raw[:20]), chunk(""), chunk(raw[20:]))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetRecipients(), 1)
	got, err := c.GetMessage(t.Context(), authed(&corev1.GetMessageRequest{MessageId: res.Msg.GetMessageId()}, "a"))
	require.NoError(t, err)
	assert.Equal(t, int64(len(raw)), got.Msg.GetMessage().GetSizeBytes())
	assert.Equal(t, corev1.RecipientType_RECIPIENT_TYPE_UNSPECIFIED, got.Msg.GetMessage().GetRecipients()[0].GetType())
}

func TestSubmitErrors(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", rpc.MaxSubmitChunk+1)
	cases := []struct {
		name   string
		token  string
		frames []*corev1.SubmitMessageRequest
		want   reason.Reason
	}{
		{"unauthenticated", "", []*corev1.SubmitMessageRequest{env(0), chunk(raw)}, reason.Unauthenticated},
		{"no frames", "a", nil, reason.InvalidArgument},
		{"chunk first", "a", []*corev1.SubmitMessageRequest{chunk(raw)}, reason.InvalidArgument},
		{"second envelope", "a", []*corev1.SubmitMessageRequest{env(0), chunk("From: a"), env(0)}, reason.InvalidArgument},
		{"chunk too large", "a", []*corev1.SubmitMessageRequest{env(0), chunk(big)}, reason.InvalidArgument},
		{"bad stream", "a", []*corev1.SubmitMessageRequest{env(7), chunk(raw)}, reason.InvalidArgument},
		{"bare lf", "a", []*corev1.SubmitMessageRequest{env(0), chunk("From: billing@acme.com\n\nx")}, reason.ContentRejected},
		{"marketing scope missing", "b", []*corev1.SubmitMessageRequest{env(corev1.Stream_STREAM_MARKETING), chunk(raw)}, reason.UnauthorizedScope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newClient(t, nil)
			_, err := submit(t, c, tc.token, tc.frames...)
			requireReason(t, err, tc.want)
		})
	}
}
