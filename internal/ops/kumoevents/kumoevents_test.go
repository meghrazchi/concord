package kumoevents_test

import (
	"context"
	"encoding/json"
	"io"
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
	"github.com/meghrazchi/concord/internal/ops/kumoevents"
)

var (
	secret = strings.Repeat("h", 32)
	token  = strings.Repeat("t", 32)
)

type fakeCore struct {
	mu     sync.Mutex
	calls  [][]*corev1.DeliveryResult
	auth   []string
	err    error
	reject uint32
}

func (f *fakeCore) RecordDeliveryResults(_ context.Context, req *connect.Request[corev1.RecordDeliveryResultsRequest]) (*connect.Response[corev1.RecordDeliveryResultsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.Msg.GetResults())
	f.auth = append(f.auth, req.Header().Get("Authorization"))
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.RecordDeliveryResultsResponse{
		Recorded: uint32(len(req.Msg.GetResults())) - f.reject, Rejected: f.reject,
	}), nil
}

func server(t *testing.T, core kumoevents.Recorder) *httptest.Server {
	t.Helper()
	h, err := kumoevents.New(core, kumoevents.Options{Secret: secret})
	require.NoError(t, err)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// reply is a response read to the end.
type reply struct {
	StatusCode int
	Header     http.Header
}

func post(t *testing.T, srv *httptest.Server, auth, contentType, body string) (reply, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+kumoevents.Path, strings.NewReader(body))
	require.NoError(t, err)
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return reply{StatusCode: resp.StatusCode, Header: resp.Header}, string(b)
}

const bounce = `{"type":"Bounce","id":"spool-1","sender":"bxyz@bounce.acme.test","recipient":"gone@example.org",
"queue":"example.org","site":"","size":10,"response":{"code":550,"enhanced_code":{"class":5,"subject":1,"detail":1},
"content":"user unknown","command":null},"timestamp":1764928800,"event_time":"2026-12-05T10:00:00.123Z",
"created":1764928700,"num_attempts":1,"bounce_classification":"Uncategorized","meta":{},"headers":{},"nodeid":"n"}`

func TestIngestSingleRecord(t *testing.T) {
	t.Parallel()
	core := &fakeCore{}
	resp, body := post(t, server(t, core), secret, "application/json; charset=utf-8", bounce)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var sum map[string]int
	require.NoError(t, json.Unmarshal([]byte(body), &sum))
	assert.Equal(t, map[string]int{"recorded": 1, "rejected": 0, "ignored": 0}, sum)
	require.Len(t, core.calls, 1)
	got := core.calls[0][0]
	assert.Equal(t, corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_BOUNCE, got.GetKind())
	assert.Equal(t, "bxyz@bounce.acme.test", got.GetReturnPath())
	assert.Equal(t, "gone@example.org", got.GetRecipient())
	assert.Equal(t, uint32(550), got.GetSmtpCode())
	assert.Equal(t, "5.1.1", got.GetEnhancedStatus())
	assert.Equal(t, "user unknown", got.GetDiagnostic())
	assert.Equal(t, time.Date(2026, 12, 5, 10, 0, 0, 123e6, time.UTC), got.GetOccurTime().AsTime())
	assert.True(t, strings.HasPrefix(got.GetEventKey(), "kumo:"))
	assert.LessOrEqual(t, len(got.GetEventKey()), 200)

	// The same record yields the same key (idempotent redelivery).
	_, _ = post(t, server(t, core), secret, "application/json", bounce)
	assert.Equal(t, got.GetEventKey(), core.calls[1][0].GetEventKey())
}

func TestIngestArrayAndTranslation(t *testing.T) {
	t.Parallel()
	core := &fakeCore{reject: 1}
	records := `[
	{"type":"Delivery","id":"a","sender":"s1","recipient":["r1@x","r2@x"],"response":{"code":250,"content":"ok"},"timestamp":1764928800,"num_attempts":1},
	{"type":"TransientFailure","id":"a","sender":"s1","recipient":"r1@x","response":{"code":451,"content":"later"},"timestamp":1764928801,"num_attempts":2},
	{"type":"Expiration","id":"b","sender":"s2","recipient":"r3@x","response":{"code":0,"content":"expired"},"num_attempts":9},
	{"type":"Feedback","id":"c","sender":"fbl@yahoo.example","recipient":"someone@ours","response":{"code":200,"content":""},"timestamp":5,
	 "feedback_report":{"feedback_type":"abuse","original_mail_from":"<bverp@bounce.acme.test>","original_rcpto_to":["victim@example.org"]}},
	{"type":"Feedback","id":"f","sender":"jmrp@outlook.example","recipient":"fbl@bounce.acme.test","response":{"code":200,"content":""},"timestamp":6,
	 "feedback_report":{"feedback_type":"abuse","original_mail_from":"<bverp2@bounce.acme.test>"}},
	{"type":"Reception","id":"d","sender":"s","recipient":"r","response":{"code":250}},
	{"type":"AdminRebind","id":"e"}
	]`
	resp, body := post(t, server(t, core), secret, "application/json", records)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.JSONEq(t, `{"recorded":4,"rejected":1,"ignored":2}`, body)
	got := core.calls[0]
	require.Len(t, got, 5)
	assert.Equal(t, "r1@x", got[0].GetRecipient(), "the first of several recipients")
	assert.Equal(t, time.Unix(1764928800, 0).UTC(), got[0].GetOccurTime().AsTime())
	assert.NotEqual(t, got[0].GetEventKey(), got[1].GetEventKey(), "attempts of one message are distinct events")
	assert.Equal(t, corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_TRANSIENT_FAILURE, got[1].GetKind())
	assert.Equal(t, corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_EXPIRATION, got[2].GetKind())
	assert.Nil(t, got[2].GetOccurTime())
	assert.Equal(t, uint32(0), got[2].GetSmtpCode())
	fb := got[3]
	assert.Equal(t, corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_FEEDBACK, fb.GetKind())
	assert.Equal(t, "abuse", fb.GetFeedbackType())
	assert.Equal(t, "bverp@bounce.acme.test", fb.GetReturnPath(), "a complaint is attributed by the original envelope sender")
	assert.Equal(t, "victim@example.org", fb.GetRecipient())
	// A redacted report (Microsoft JMRP) must not name the FBL mailbox as
	// the recipient, or the core rejects the complaint.
	redacted := got[4]
	assert.Equal(t, "bverp2@bounce.acme.test", redacted.GetReturnPath())
	assert.Empty(t, redacted.GetRecipient(), "the VERP token names the recipient")
}

func TestIngestBatchesLargeRequests(t *testing.T) {
	t.Parallel()
	core := &fakeCore{}
	var b strings.Builder
	b.WriteString("[")
	for i := range 700 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":"Delivery","id":"m` + strings.Repeat("x", i%7) + `","sender":"s","recipient":"r","num_attempts":` + jsonInt(i) + `}`)
	}
	b.WriteString("]")
	resp, body := post(t, server(t, core), secret, "application/json", b.String())
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Len(t, core.calls, 2)
	assert.Len(t, core.calls[0], 500)
	assert.Len(t, core.calls[1], 200)
}

func jsonInt(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

func TestIngestRefusals(t *testing.T) {
	t.Parallel()
	core := &fakeCore{}
	srv := server(t, core)
	tooMany := "[" + strings.TrimSuffix(strings.Repeat(`{"type":"Delivery"},`, kumoevents.MaxRecords+1), ",") + "]"
	cases := []struct {
		name, auth, ct, body string
		want                 int
	}{
		{"no auth", "", "application/json", bounce, http.StatusUnauthorized},
		{"wrong secret", strings.Repeat("x", 32), "application/json", bounce, http.StatusUnauthorized},
		{"service token is not the hook secret", token, "application/json", bounce, http.StatusUnauthorized},
		{"content type", secret, "text/plain", bounce, http.StatusUnsupportedMediaType},
		{"empty", secret, "application/json", "  ", http.StatusBadRequest},
		{"malformed", secret, "application/json", "{", http.StatusBadRequest},
		{"malformed array", secret, "application/json", "[1,", http.StatusBadRequest},
		{"too many", secret, "application/json", tooMany, http.StatusBadRequest},
		{"too large", secret, "application/json", `"` + strings.Repeat("a", kumoevents.MaxBodyBytes) + `"`, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		resp, _ := post(t, srv, tc.auth, tc.ct, tc.body)
		assert.Equal(t, tc.want, resp.StatusCode, tc.name)
	}
	assert.Empty(t, core.calls, "nothing reached the core")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+kumoevents.Path, http.NoBody)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}

func TestIngestCoreErrors(t *testing.T) {
	t.Parallel()
	for code, want := range map[connect.Code]int{
		connect.CodeUnavailable:     http.StatusServiceUnavailable,
		connect.CodeInternal:        http.StatusServiceUnavailable,
		connect.CodeUnauthenticated: http.StatusServiceUnavailable,
		connect.CodeInvalidArgument: http.StatusBadRequest,
	} {
		core := &fakeCore{err: connect.NewError(code, nil)}
		resp, _ := post(t, server(t, core), secret, "application/json", bounce)
		assert.Equal(t, want, resp.StatusCode, code.String())
		if want == http.StatusServiceUnavailable {
			assert.Equal(t, "30", resp.Header.Get("Retry-After"))
		}
	}
}

func TestNewValidates(t *testing.T) {
	t.Parallel()
	_, err := kumoevents.New(nil, kumoevents.Options{Secret: secret})
	require.Error(t, err)
	_, err = kumoevents.New(&fakeCore{}, kumoevents.Options{Secret: "short"})
	require.Error(t, err)
}

// coreServer implements the core RPC and records the presented token.
type coreServer struct {
	corev1connect.UnimplementedDeliveryEventServiceHandler
	auth chan string
}

func (c *coreServer) RecordDeliveryResults(_ context.Context, req *connect.Request[corev1.RecordDeliveryResultsRequest]) (*connect.Response[corev1.RecordDeliveryResultsResponse], error) {
	c.auth <- req.Header().Get("Authorization")
	return connect.NewResponse(&corev1.RecordDeliveryResultsResponse{Recorded: uint32(len(req.Msg.GetResults()))}), nil
}

func TestSetupRelaysToTheCoreWithTheWorkerToken(t *testing.T) {
	t.Parallel()
	eventService := &coreServer{auth: make(chan string, 1)}
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewDeliveryEventServiceHandler(eventService))
	core := httptest.NewServer(mux)
	t.Cleanup(core.Close)

	h, err := kumoevents.Setup(kumoevents.Config{HookSecret: secret, CoreURL: core.URL + "/", WorkerToken: token}, core.Client(), nil)
	require.NoError(t, err)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	resp, body := post(t, srv, secret, "application/json", bounce)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, "Bearer "+token, <-eventService.auth)

	_, err = kumoevents.Setup(kumoevents.Config{HookSecret: "short"}, core.Client(), nil)
	require.Error(t, err)
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()
	off := kumoevents.Config{}
	require.NoError(t, off.Validate())
	require.ErrorContains(t, (&kumoevents.Config{HookSecret: "short"}).Validate(), "CONCORD_KUMO_HOOK_SECRET")
	// The core settings come from the worker's configuration: Setup checks
	// them, and never echoes their values.
	good := kumoevents.Config{HookSecret: secret}
	require.NoError(t, good.Validate())
	for name, bad := range map[string]kumoevents.Config{
		"CONCORD_CORE_URL":     {HookSecret: secret, CoreURL: "core:8080", WorkerToken: token},
		"CONCORD_WORKER_TOKEN": {HookSecret: secret, CoreURL: "https://core", WorkerToken: "short"},
	} {
		_, err := kumoevents.Setup(bad, http.DefaultClient, nil) // shared-transport-ok: Setup fails validation before any request
		require.ErrorContains(t, err, name)
		assert.NotContains(t, err.Error(), "short")
	}
}

// TestRotationAcceptsBothSecrets guards the hook-secret rotation: records
// signed with either secret are accepted, so no window refuses them.
func TestRotationAcceptsBothSecrets(t *testing.T) {
	t.Parallel()
	core := &fakeCore{}
	next := strings.Repeat("n", 32)
	h, err := kumoevents.New(core, kumoevents.Options{Secret: next, PreviousSecret: secret})
	require.NoError(t, err)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, s := range []string{next, secret} {
		resp, body := post(t, srv, s, "application/json", bounce)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
	}
	resp, _ := post(t, srv, strings.Repeat("x", 32), "application/json", bounce)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	_, err = kumoevents.New(core, kumoevents.Options{Secret: next, PreviousSecret: "short"})
	require.Error(t, err)
	cfg := kumoevents.Config{HookSecret: next, HookSecretPrevious: "short", CoreURL: "https://core", WorkerToken: token}
	require.Error(t, cfg.Validate())
	cfg.HookSecretPrevious = secret
	require.NoError(t, cfg.Validate())
}
