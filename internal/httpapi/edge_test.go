package httpapi_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/httpapi"
)

const (
	edgeTok   = "edge-service-token-0123456789abcdef"
	unsubHost = "unsub.concord.test"
)

// goodToken has the syntax of a token (84 base64url characters) and is
// obviously synthetic.
var goodToken = strings.Repeat("Ab", 42)

// fakeEdgeCore is the core's EdgeService: goodToken is the only valid
// token, acme.test the only verified domain.
type fakeEdgeCore struct {
	mu           sync.Mutex
	checks       int
	unsubscribed []string
	confirmed    []string
	requestIDs   []string
	auth         []string
	domains      []string
	tracking     []*corev1.TrackingRequest
	webhooks     []*corev1.HandleBillingWebhookRequest
	destination  string
	err          error
}

func (f *fakeEdgeCore) record(h http.Header) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, h.Get("Authorization"))
	return f.err
}

func (f *fakeEdgeCore) CheckUnsubscribeToken(_ context.Context, r *connect.Request[corev1.CheckUnsubscribeTokenRequest]) (*connect.Response[corev1.CheckUnsubscribeTokenResponse], error) {
	if err := f.record(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.checks++
	f.mu.Unlock()
	if r.Msg.GetToken() != goodToken {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(&corev1.CheckUnsubscribeTokenResponse{}), nil
}

func (f *fakeEdgeCore) Unsubscribe(_ context.Context, r *connect.Request[corev1.UnsubscribeRequest]) (*connect.Response[corev1.UnsubscribeResponse], error) {
	if err := f.record(r.Header()); err != nil {
		return nil, err
	}
	if r.Msg.GetToken() != goodToken {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unsubscribed = append(f.unsubscribed, r.Msg.GetToken())
	f.requestIDs = append(f.requestIDs, r.Msg.GetRequestId())
	return connect.NewResponse(&corev1.UnsubscribeResponse{AlreadyUnsubscribed: len(f.unsubscribed) > 1}), nil
}

// refusedToken is a token whose contact can no longer be subscribed.
var refusedToken = strings.Repeat("Cd", 42)

func (f *fakeEdgeCore) ConfirmContact(_ context.Context, request *connect.Request[corev1.ConfirmContactRequest]) (*connect.Response[corev1.ConfirmContactResponse], error) {
	if err := f.record(request.Header()); err != nil {
		return nil, err
	}
	switch request.Msg.GetToken() {
	case goodToken:
	case refusedToken:
		return nil, connect.NewError(connect.CodeFailedPrecondition, nil)
	default:
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirmed = append(f.confirmed, request.Msg.GetToken())
	return connect.NewResponse(&corev1.ConfirmContactResponse{AlreadyConfirmed: len(f.confirmed) > 1}), nil
}

// HandleBillingWebhook accepts the signature "t=1,v1=good" and refuses any
// other with INVALID_ARGUMENT, as the core does for one that does not verify.
func (f *fakeEdgeCore) HandleBillingWebhook(_ context.Context, r *connect.Request[corev1.HandleBillingWebhookRequest]) (*connect.Response[corev1.HandleBillingWebhookResponse], error) {
	if err := f.record(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.webhooks = append(f.webhooks, r.Msg)
	f.mu.Unlock()
	if r.Msg.GetSignature() != goodSignature {
		return nil, connect.NewError(connect.CodeInvalidArgument, nil)
	}
	return connect.NewResponse(&corev1.HandleBillingWebhookResponse{EventType: "payment_failed", Outcome: "applied"}), nil
}

const goodSignature = "t=1,v1=good"

func (f *fakeEdgeCore) GetMTASTSPolicy(_ context.Context, r *connect.Request[corev1.GetMTASTSPolicyRequest]) (*connect.Response[corev1.GetMTASTSPolicyResponse], error) {
	if err := f.record(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.domains = append(f.domains, r.Msg.GetDomain())
	f.mu.Unlock()
	if r.Msg.GetDomain() != "acme.test" {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(&corev1.GetMTASTSPolicyResponse{
		Policy: "version: STSv1\r\nmode: testing\r\nmx: mx1.concord.example\r\nmax_age: 86400\r\n", Id: "abc", MaxAgeSeconds: 86400,
	}), nil
}

func (f *fakeEdgeCore) GetMailClientConfig(_ context.Context, r *connect.Request[corev1.GetMailClientConfigRequest]) (*connect.Response[corev1.GetMailClientConfigResponse], error) {
	if err := f.record(r.Header()); err != nil {
		return nil, err
	}
	if r.Msg.GetDomain() != "acme.test" {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(&corev1.GetMailClientConfigResponse{Servers: []*corev1.MailClientServer{
		{Protocol: corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_IMAP, Host: "imap.concord.example", Port: 993, Security: corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_TLS},
		{Protocol: corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_POP3, Host: "pop.concord.example", Port: 995, Security: corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_TLS},
		{Protocol: corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_SMTP, Host: "smtp.concord.example", Port: 465, Security: corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_TLS},
		{Protocol: corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_SMTP, Host: "smtp.concord.example", Port: 587, Security: corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_STARTTLS},
	}}), nil
}

type edgeEnv struct {
	core *fakeEdgeCore
	edge *httpapi.Edge
	logs *bytes.Buffer
	now  time.Time
}

func newEdgeEnv(t *testing.T, mod func(*httpapi.EdgeOptions)) *edgeEnv {
	t.Helper()
	env := &edgeEnv{core: &fakeEdgeCore{}, logs: &bytes.Buffer{}, now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewEdgeServiceHandler(env.core))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	opts := httpapi.EdgeOptions{
		CoreURL: srv.URL, Token: edgeTok, UnsubscribeHost: unsubHost, HTTPClient: srv.Client(),
		Logger: slog.New(slog.NewJSONHandler(env.logs, nil)), Now: func() time.Time { return env.now },
		RateLimit: httpapi.RateLimit{Rate: 100, Burst: 100},
	}
	if mod != nil {
		mod(&opts)
	}
	edge, err := httpapi.NewEdge(opts)
	require.NoError(t, err)
	env.edge = edge
	return env
}

func (e *edgeEnv) do(t *testing.T, method, host, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, body)
	r.Host = host
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	e.edge.ServeHTTP(w, r)
	return w
}

func oneClick() io.Reader { return strings.NewReader("List-Unsubscribe=One-Click") }

const formType = "application/x-www-form-urlencoded"

func TestEdgeGetShowsConfirmationWithoutUnsubscribing(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	recorder := env.do(t, http.MethodGet, unsubHost, "/u/"+goodToken, "", nil)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "text/html; charset=utf-8", recorder.Header().Get("Content-Type"))
	body := recorder.Body.String()
	assert.Contains(t, body, `<form method="post" action="/u/`+goodToken+`">`)
	assert.Contains(t, body, `name="List-Unsubscribe" value="One-Click"`)
	csp := recorder.Header().Get("Content-Security-Policy")
	assert.Contains(t, csp, "default-src 'none'")
	assert.Contains(t, csp, "form-action 'self'")
	assert.Contains(t, csp, "style-src 'sha256-")
	assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	assert.Equal(t, 1, env.core.checks)
	assert.Empty(t, env.core.unsubscribed, "GET never unsubscribes (link scanners prefetch)")

	recorder = env.do(t, http.MethodHead, unsubHost, "/u/"+goodToken, "", nil)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Empty(t, env.core.unsubscribed)
	assert.Equal(t, []string{"Bearer " + edgeTok, "Bearer " + edgeTok}, env.core.auth, "the edge authenticates with its service token")
}

func TestEdgeOneClickPost(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	recorder := env.do(t, http.MethodPost, unsubHost, "/u/"+goodToken, formType, oneClick())
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "You have been unsubscribed")
	require.Len(t, env.core.unsubscribed, 1)
	assert.Equal(t, recorder.Header().Get("X-Request-Id"), env.core.requestIDs[0])

	// Idempotent: a repeat answers the same.
	recorder = env.do(t, http.MethodPost, unsubHost, "/u/"+goodToken, formType+"; charset=utf-8", oneClick())
	assert.Equal(t, http.StatusOK, recorder.Code)

	// Multipart bodies are accepted (RFC 8058 §3.1).
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	require.NoError(t, mw.WriteField("List-Unsubscribe", "One-Click"))
	require.NoError(t, mw.Close())
	recorder = env.do(t, http.MethodPost, unsubHost, "/u/"+goodToken, mw.FormDataContentType(), &b)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Len(t, env.core.unsubscribed, 3)
	assert.NotContains(t, env.logs.String(), goodToken, "tokens are never logged")
	assert.Contains(t, env.logs.String(), `"route":"POST /u/{token}"`)
}

func TestEdgeContactConfirmation(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	recorder := env.do(t, http.MethodGet, unsubHost, "/c/"+goodToken, "", nil)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), `<form method="post" action="/c/`+goodToken+`">`)
	assert.Empty(t, env.core.confirmed, "GET never confirms (link scanners prefetch)")

	recorder = env.do(t, http.MethodPost, unsubHost, "/c/"+goodToken, "", nil)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "Subscription confirmed")
	recorder = env.do(t, http.MethodPost, unsubHost, "/c/"+goodToken, "", nil)
	assert.Equal(t, http.StatusOK, recorder.Code, "a second click answers the same")
	assert.Len(t, env.core.confirmed, 2)

	recorder = env.do(t, http.MethodPost, unsubHost, "/c/"+refusedToken, "", nil)
	assert.Equal(t, http.StatusConflict, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "can no longer be subscribed")
	recorder = env.do(t, http.MethodPost, unsubHost, "/c/"+strings.Repeat("Zz", 42), "", nil)
	assert.Equal(t, http.StatusNotFound, recorder.Code, "every unknown token is the same 404")
	recorder = env.do(t, http.MethodPost, unsubHost, "/c/"+strings.Repeat("a", httpapi.MaxUnsubscribeToken+1), "", nil)
	assert.Equal(t, http.StatusNotFound, recorder.Code)
	recorder = env.do(t, http.MethodPost, "other.example", "/c/"+goodToken, "", nil)
	assert.Equal(t, http.StatusNotFound, recorder.Code, "only the unsubscribe host serves it")

	env.core.err = connect.NewError(connect.CodeUnavailable, nil)
	recorder = env.do(t, http.MethodPost, unsubHost, "/c/"+goodToken, "", nil)
	assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
}

func TestEdgeOneClickBodyIsRequired(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	var body bytes.Buffer
	formWriter := multipart.NewWriter(&body)
	require.NoError(t, formWriter.WriteField("List-Unsubscribe", "Yes"))
	require.NoError(t, formWriter.Close())
	for name, tc := range map[string]struct {
		ct   string
		body io.Reader
	}{
		"no body":         {formType, http.NoBody},
		"wrong value":     {formType, strings.NewReader("List-Unsubscribe=Yes")},
		"no content type": {"", oneClick()},
		"json":            {"application/json", strings.NewReader(`{"List-Unsubscribe":"One-Click"}`)},
		"bad media type":  {"multipart/", oneClick()},
		"broken form":     {formType, strings.NewReader("%zz")},
		"broken mp":       {"multipart/form-data; boundary=x", oneClick()},
		"mp wrong value":  {formWriter.FormDataContentType(), &body},
		"too large":       {formType, strings.NewReader("List-Unsubscribe=One-Click&x=" + strings.Repeat("a", httpapi.MaxEdgeBodyBytes))},
	} {
		w := env.do(t, http.MethodPost, unsubHost, "/u/"+goodToken, tc.ct, tc.body)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
	}
	assert.Empty(t, env.core.unsubscribed)
}

// TestEdgeUniformNotFound: unknown hosts, paths, methods and invalid tokens
// all get the same 404, and malformed input never reaches the core.
func TestEdgeUniformNotFound(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	bodies := make([]string, 0, 19)
	for name, tc := range map[string]struct{ method, host, path string }{
		"unknown host":        {http.MethodGet, "api.concord.test", "/u/" + goodToken},
		"no host":             {http.MethodGet, "", "/u/" + goodToken},
		"unknown path":        {http.MethodGet, unsubHost, "/v1/messages"},
		"root":                {http.MethodGet, unsubHost, "/"},
		"put":                 {http.MethodPut, unsubHost, "/u/" + goodToken},
		"forged token":        {http.MethodGet, unsubHost, "/u/" + strings.Repeat("A", len(goodToken))},
		"bad token syntax":    {http.MethodGet, unsubHost, "/u/abc$def"},
		"huge token":          {http.MethodGet, unsubHost, "/u/" + strings.Repeat("A", 300)},
		"policy on unsub":     {http.MethodGet, unsubHost, "/.well-known/mta-sts.txt"},
		"unsub on mta-sts":    {http.MethodGet, "mta-sts.acme.test", "/u/" + goodToken},
		"unknown domain":      {http.MethodGet, "mta-sts.unknown.test", "/.well-known/mta-sts.txt"},
		"policy post":         {http.MethodPost, "mta-sts.acme.test", "/.well-known/mta-sts.txt"},
		"bare mta-sts":        {http.MethodGet, "mta-sts.", "/.well-known/mta-sts.txt"},
		"single label":        {http.MethodGet, "mta-sts.localhost", "/.well-known/mta-sts.txt"},
		"bad label":           {http.MethodGet, "mta-sts.-acme.test", "/.well-known/mta-sts.txt"},
		"underscore":          {http.MethodGet, "mta-sts.ac_me.test", "/.well-known/mta-sts.txt"},
		"empty label":         {http.MethodGet, "mta-sts.acme..test", "/.well-known/mta-sts.txt"},
		"policy wrong path":   {http.MethodGet, "mta-sts.acme.test", "/.well-known/mta-sts"},
		"policy path escaped": {http.MethodGet, "mta-sts.acme.test", "/.well-known/../.well-known/mta-sts.txt/x"},
	} {
		w := env.do(t, tc.method, tc.host, tc.path, "", nil)
		assert.Equal(t, http.StatusNotFound, w.Code, name)
		assert.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"), name)
		assert.Empty(t, w.Header().Get("Allow"), name)
		bodies = append(bodies, w.Body.String())
	}
	for _, b := range bodies {
		assert.Equal(t, bodies[0], b, "one 404 body for every case")
	}
	assert.Equal(t, []string{"unknown.test"}, env.core.domains, "only well-formed policy hosts reach the core")
	assert.Equal(t, 1, env.core.checks, "only well-formed tokens reach the core")
}

func TestEdgeMTASTSPolicy(t *testing.T) {
	t.Parallel()
	e := newEdgeEnv(t, nil)
	for _, host := range []string{"mta-sts.acme.test", "MTA-STS.Acme.Test", "mta-sts.acme.test:443", "mta-sts.acme.test."} {
		w := e.do(t, http.MethodGet, host, "/.well-known/mta-sts.txt", "", nil)
		require.Equal(t, http.StatusOK, w.Code, host)
		assert.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
		assert.Equal(t, "version: STSv1\r\nmode: testing\r\nmx: mx1.concord.example\r\nmax_age: 86400\r\n", w.Body.String())
		assert.Equal(t, "public, max-age=300", w.Header().Get("Cache-Control"))
		assert.Equal(t, "max-age=31536000", w.Header().Get("Strict-Transport-Security"))
	}
	assert.Equal(t, []string{"acme.test", "acme.test", "acme.test", "acme.test"}, e.core.domains)
}

func TestEdgeSecurityHeaders(t *testing.T) {
	t.Parallel()
	e := newEdgeEnv(t, nil)
	for _, w := range []*httptest.ResponseRecorder{
		e.do(t, http.MethodGet, unsubHost, "/u/"+goodToken, "", nil),
		e.do(t, http.MethodGet, "nowhere.test", "/", "", nil),
	} {
		h := w.Header()
		assert.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
		assert.Equal(t, "DENY", h.Get("X-Frame-Options"))
		assert.Equal(t, "no-referrer", h.Get("Referrer-Policy"))
		assert.NotEmpty(t, h.Get("Strict-Transport-Security"))
		assert.Equal(t, "same-origin", h.Get("Cross-Origin-Resource-Policy"))
		assert.NotEmpty(t, h.Get("X-Request-Id"))
		assert.Empty(t, h.Values("Set-Cookie"), "the edge sets no cookies")
	}
}

func TestEdgeCoreUnavailable(t *testing.T) {
	t.Parallel()
	e := newEdgeEnv(t, nil)
	e.core.err = connect.NewError(connect.CodeUnavailable, nil)
	for _, w := range []*httptest.ResponseRecorder{
		e.do(t, http.MethodPost, unsubHost, "/u/"+goodToken, formType, oneClick()),
		e.do(t, http.MethodGet, unsubHost, "/u/"+goodToken, "", nil),
		e.do(t, http.MethodGet, "mta-sts.acme.test", "/.well-known/mta-sts.txt", "", nil),
	} {
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Equal(t, "5", w.Header().Get("Retry-After"))
	}
	assert.NotContains(t, e.logs.String(), goodToken)
}

func TestEdgeRateLimitPerClient(t *testing.T) {
	t.Parallel()
	trusted := netip.MustParsePrefix("10.0.0.0/8")
	env := newEdgeEnv(t, func(o *httpapi.EdgeOptions) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 2}
		o.TrustedProxies = []netip.Prefix{trusted}
	})
	get := func(peer, xff string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/.well-known/mta-sts.txt", http.NoBody)
		r.Host, r.RemoteAddr = "mta-sts.acme.test", peer+":4000"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		w := httptest.NewRecorder()
		env.edge.ServeHTTP(w, r)
		return w
	}
	assert.Equal(t, http.StatusOK, get("10.0.0.1", "198.51.100.7").Code)
	assert.Equal(t, http.StatusOK, get("10.0.0.2", "198.51.100.7").Code)
	w := get("10.0.0.1", "198.51.100.7")
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "the client behind the proxy is limited, whichever proxy it uses")
	assert.Equal(t, "1", w.Header().Get("Retry-After"))
	assert.Equal(t, "2", w.Header().Get("RateLimit-Limit"))
	assert.Equal(t, http.StatusOK, get("10.0.0.1", "198.51.100.8").Code, "another client has its own bucket")
	assert.Equal(t, http.StatusOK, get("203.0.113.9", "198.51.100.7").Code, "an untrusted peer's header is ignored")

	env.now = env.now.Add(2 * time.Second)
	assert.Equal(t, http.StatusOK, get("10.0.0.1", "198.51.100.7").Code, "the bucket refills")
}

func TestNewEdgeValidation(t *testing.T) {
	t.Parallel()
	_, err := httpapi.NewEdge(httpapi.EdgeOptions{CoreURL: "core:8080", Token: edgeTok})
	require.Error(t, err)
	_, err = httpapi.NewEdge(httpapi.EdgeOptions{CoreURL: "http://core:8080", Token: "short"})
	require.Error(t, err)
	edge, err := httpapi.NewEdge(httpapi.EdgeOptions{CoreURL: "http://core:8080", Token: edgeTok})
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/u/"+goodToken, http.NoBody)
	r.Host = unsubHost
	w := httptest.NewRecorder()
	edge.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code, "without an unsubscribe host only MTA-STS is served")
}
