package smtpd

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// waitTimeout bounds every wait on the fake core so a broken test fails
// instead of hanging.
const waitTimeout = 20 * time.Second

// submission is what the fake core received on one SubmitMessage stream.
type submission struct {
	key    string
	env    *corev1.SubmitEnvelope
	data   []byte
	chunks []int
	clean  bool // the stream ended with a normal close
}

// fakeCore implements the two core services the server calls.
type fakeCore struct {
	corev1connect.UnimplementedCredentialServiceHandler
	corev1connect.UnimplementedMessageServiceHandler

	mu         sync.Mutex
	principals map[string]*corev1.Principal
	authErr    error
	authCalls  int
	// clientAddress is the address forwarded with the last Authenticate.
	clientAddress string
	submitFn      func(*submission) (*corev1.SubmitMessageResponse, error)
	subs          []*submission
	done          chan *submission // every finished stream, buffered
	firstChunk    chan struct{}    // closed on the first chunk of the first stream
	firstOnce     sync.Once
}

func newFakeCore() *fakeCore {
	return &fakeCore{
		principals: map[string]*corev1.Principal{},
		done:       make(chan *submission, 64),
		firstChunk: make(chan struct{}),
	}
}

// addKey registers a new key of kind (as seen in its prefix) that the core
// resolves to a principal of principalKind.
func (f *fakeCore) addKey(t *testing.T, kind authn.Kind, principalKind corev1.CredentialKind) (user, pass string) {
	t.Helper()
	k, err := authn.Generate(kind)
	require.NoError(t, err)
	full := k.Reveal()
	f.mu.Lock()
	f.principals[full] = &corev1.Principal{OrgId: "org_test", CredentialId: "cred_" + k.KeyID(), Kind: principalKind}
	f.mu.Unlock()
	return k.Prefix(), full[len(k.Prefix())+1:]
}

func (f *fakeCore) setSubmit(fn func(*submission) (*corev1.SubmitMessageResponse, error)) {
	f.mu.Lock()
	f.submitFn = fn
	f.mu.Unlock()
}

func (f *fakeCore) setAuthErr(err error) {
	f.mu.Lock()
	f.authErr = err
	f.mu.Unlock()
}

func (f *fakeCore) Authenticate(_ context.Context, req *connect.Request[corev1.AuthenticateRequest]) (*connect.Response[corev1.AuthenticateResponse], error) {
	key, err := authn.BearerToken(req.Header())
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authCalls++
	f.clientAddress = req.Header().Get(clientip.Header)
	if f.authErr != nil {
		return nil, f.authErr
	}
	p, ok := f.principals[key]
	if err != nil || !ok || p.GetKind() == corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX {
		return nil, reason.Errorf(reason.Unauthenticated, "")
	}
	return connect.NewResponse(&corev1.AuthenticateResponse{Principal: p}), nil
}

// AuthenticateMailbox resolves mailbox bearers like the core: a key of any
// other kind is unauthenticated here, and a mailbox bearer is unauthenticated
// in Authenticate.
func (f *fakeCore) AuthenticateMailbox(_ context.Context, req *connect.Request[corev1.AuthenticateMailboxRequest]) (*connect.Response[corev1.AuthenticateMailboxResponse], error) {
	key, err := authn.BearerToken(req.Header())
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authCalls++
	p, ok := f.principals[key]
	if err != nil || !ok || p.GetKind() != corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX {
		return nil, reason.Errorf(reason.Unauthenticated, "")
	}
	return connect.NewResponse(&corev1.AuthenticateMailboxResponse{Principal: p}), nil
}

func (f *fakeCore) SubmitMessage(_ context.Context, stream *connect.ClientStream[corev1.SubmitMessageRequest]) (*connect.Response[corev1.SubmitMessageResponse], error) {
	sub := &submission{}
	sub.key, _ = authn.BearerToken(stream.RequestHeader())
	for stream.Receive() {
		switch fr := stream.Msg().GetFrame().(type) {
		case *corev1.SubmitMessageRequest_Envelope:
			sub.env = fr.Envelope
		case *corev1.SubmitMessageRequest_Chunk:
			sub.chunks = append(sub.chunks, len(fr.Chunk))
			sub.data = append(sub.data, fr.Chunk...)
			f.firstOnce.Do(func() { close(f.firstChunk) })
		}
	}
	sub.clean = stream.Err() == nil
	f.mu.Lock()
	f.subs = append(f.subs, sub)
	fn := f.submitFn
	f.mu.Unlock()
	f.done <- sub
	if !sub.clean {
		return nil, connect.NewError(connect.CodeCanceled, errors.New("aborted"))
	}
	if fn != nil {
		resp, err := fn(sub)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(resp), nil
	}
	return connect.NewResponse(queuedAll(sub)), nil
}

func queuedAll(sub *submission) *corev1.SubmitMessageResponse {
	resp := &corev1.SubmitMessageResponse{MessageId: "msg_test1"}
	for _, r := range sub.env.GetRcptTo() {
		resp.Recipients = append(resp.Recipients, &corev1.RecipientResult{Email: r, Status: corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED})
	}
	return resp
}

func (f *fakeCore) submissions() []*submission {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*submission(nil), f.subs...)
}

func (f *fakeCore) cleanSubmissions() int {
	n := 0
	for _, s := range f.submissions() {
		if s.clean {
			n++
		}
	}
	return n
}

// wait returns the next finished stream.
func (f *fakeCore) wait(t *testing.T) *submission {
	t.Helper()
	select {
	case s := <-f.done:
		return s
	case <-time.After(waitTimeout):
		t.Fatal("timed out waiting for the core to receive a submission")
		return nil
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	core  *fakeCore
	srv   *Server
	clock *clock.Manual
	logs  *syncBuffer
}

// startCore serves the fake core over h2c, as concord-core does.
func startCore(t *testing.T, core *fakeCore) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewCredentialServiceHandler(core))
	mux.Handle(corev1connect.NewMessageServiceHandler(core))
	ts := httptest.NewUnstartedServer(mux)
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	ts.Config.Protocols = &p
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.URL
}

func testTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	cert, err := SelfSignedCertificate("localhost", time.Now())
	require.NoError(t, err)
	return NewTLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil })
}

func newHarness(t *testing.T, mutate func(*Options)) *harness {
	t.Helper()
	core := newFakeCore()
	url := startCore(t, core)
	httpClient := clientip.Forward(NewCoreHTTPClient(url))
	harness := &harness{core: core, clock: clock.NewManual(time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)), logs: &syncBuffer{}}
	opts := Options{
		Hostname:       "smtp.test",
		SubmissionAddr: "127.0.0.1:0",
		SMTPSAddr:      "127.0.0.1:0",
		TLSConfig:      testTLSConfig(t),
		Credentials:    corev1connect.NewCredentialServiceClient(httpClient, url),
		Messages:       corev1connect.NewMessageServiceClient(httpClient, url),
		Clock:          harness.clock,
		Logger:         slog.New(slog.NewJSONHandler(harness.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		IdleTimeout:    waitTimeout,
		DataTimeout:    waitTimeout,
	}
	if mutate != nil {
		mutate(&opts)
	}
	srv, err := New(opts)
	require.NoError(t, err)
	require.NoError(t, srv.Start(t.Context()))
	harness.srv = srv
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), waitTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return harness
}

func (h *harness) addr(name string) string { return h.srv.Addr(name).String() }

func clientTLS() *tls.Config {
	return &tls.Config{InsecureSkipVerify: true, ServerName: "localhost", MinVersion: tls.VersionTLS12}
}

func (h *harness) dialStartTLS(t *testing.T) *smtp.Client {
	t.Helper()
	c, err := smtp.DialStartTLS(h.addr(ListenerSubmission), clientTLS())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (h *harness) dialTLS(t *testing.T) *smtp.Client {
	t.Helper()
	c, err := smtp.DialTLS(h.addr(ListenerSMTPS), clientTLS())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// authedClient returns an implicit-TLS client authenticated with a new smtp
// key.
func (h *harness) authedClient(t *testing.T) *smtp.Client {
	t.Helper()
	user, pass := h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	c := h.dialTLS(t)
	require.NoError(t, c.Auth(sasl.NewPlainClient("", user, pass)))
	return c
}

// send runs one transaction and returns the DATA reply (or its error).
func send(t *testing.T, c *smtp.Client, to []string, body string) (*smtp.DataResponse, error) {
	t.Helper()
	require.NoError(t, c.Mail("billing@acme.test", nil))
	for _, r := range to {
		require.NoError(t, c.Rcpt(r, nil))
	}
	w, err := c.Data()
	require.NoError(t, err)
	_, err = w.Write([]byte(body))
	require.NoError(t, err)
	return w.CloseWithResponse()
}

func smtpErr(t *testing.T, err error) *smtp.SMTPError {
	t.Helper()
	var serr *smtp.SMTPError
	require.ErrorAs(t, err, &serr)
	return serr
}

// rawClient speaks SMTP byte for byte, for smuggling vectors that a real
// client library would normalize.
type rawClient struct {
	conn net.Conn
	tp   *textproto.Conn
}

func (h *harness) raw(t *testing.T) *rawClient {
	t.Helper()
	r := h.dial(t)
	code, _ := r.cmd(t, "EHLO client.test")
	require.Equal(t, 250, code)
	return r
}

// dial connects over implicit TLS and reads the banner, without EHLO.
func (h *harness) dial(t *testing.T) *rawClient {
	t.Helper()
	d := tls.Dialer{Config: clientTLS()}
	conn, err := d.DialContext(t.Context(), "tcp", h.addr(ListenerSMTPS))
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(waitTimeout)))
	t.Cleanup(func() { _ = conn.Close() })
	r := &rawClient{conn: conn, tp: textproto.NewConn(conn)}
	code, _ := r.read(t)
	require.Equal(t, 220, code)
	return r
}

func (r *rawClient) read(t *testing.T) (int, string) {
	t.Helper()
	code, msg, err := r.tp.ReadResponse(0)
	var perr *textproto.Error
	if err != nil && !errors.As(err, &perr) {
		require.NoError(t, err)
	}
	return code, msg
}

func (r *rawClient) cmd(t *testing.T, line string) (int, string) {
	t.Helper()
	require.NoError(t, r.tp.PrintfLine("%s", line))
	return r.read(t)
}

func (r *rawClient) write(t *testing.T, b []byte) {
	t.Helper()
	_, err := r.conn.Write(b)
	require.NoError(t, err)
}

func (r *rawClient) auth(t *testing.T, user, pass string) {
	t.Helper()
	code, _ := r.cmd(t, "AUTH PLAIN "+base64.StdEncoding.EncodeToString([]byte("\x00"+user+"\x00"+pass)))
	require.Equal(t, 235, code)
}

// startData authenticates and opens DATA for one recipient.
func (h *harness) startData(t *testing.T) *rawClient {
	t.Helper()
	user, pass := h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	r := h.raw(t)
	r.auth(t, user, pass)
	code, _ := r.cmd(t, "MAIL FROM:<billing@acme.test>")
	require.Equal(t, 250, code)
	code, _ = r.cmd(t, "RCPT TO:<ana@example.org>")
	require.Equal(t, 250, code)
	code, _ = r.cmd(t, "DATA")
	require.Equal(t, 354, code)
	return r
}

func message(headers, body string) string {
	return strings.ReplaceAll(headers, "\n", "\r\n") + "\r\n" + body
}
