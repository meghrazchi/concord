package hook_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/inbox/hook"
	"github.com/meghrazchi/concord/internal/inbox/reports"
	"github.com/meghrazchi/concord/internal/inbox/route"
	"github.com/meghrazchi/concord/internal/platform/clamav"
	"github.com/meghrazchi/concord/internal/platform/clamav/clamavtest"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/netguard"
	"github.com/meghrazchi/concord/pkg/webhook"
)

const (
	secret     = "hook-secret-0123456789abcdef0123456789"
	previous   = "hook-secret-previous-0123456789abcdef"
	orgID      = "org_01JABCDEFGHJKMNPQRSTVWXYZ0"
	otherOrgID = "org_01JABCDEFGHJKMNPQRSTVWXYZ1"
	routeSec   = "whsec_routesecret"
	reportAddr = "dmarc+tok@reports.example"
)

var fixedNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fakeResolver struct {
	mu    sync.Mutex
	kinds map[string]*corev1.ResolveRecipientResponse
	err   error
	calls int
}

func (f *fakeResolver) ResolveRecipient(_ context.Context, r *connect.Request[corev1.ResolveRecipientRequest]) (*connect.Response[corev1.ResolveRecipientResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if res, ok := f.kinds[strings.ToLower(r.Msg.GetAddress())]; ok {
		return connect.NewResponse(res), nil
	}
	return connect.NewResponse(&corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_UNKNOWN}), nil
}

func (f *fakeResolver) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeIngester struct {
	mu   sync.Mutex
	err  error
	got  []*corev1.IngestReportRequest
	resp corev1.IngestOutcome
}

func (f *fakeIngester) IngestReport(_ context.Context, r *connect.Request[corev1.IngestReportRequest]) (*connect.Response[corev1.IngestReportResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.IngestReportResponse{Outcome: f.resp, Kind: "dmarc"}), nil
}

// receiver is a route webhook endpoint.
type receiver struct {
	mu     sync.Mutex
	status int
	bodies [][]byte
	sigs   []string
	ids    []string
	srv    *httptest.Server
}

func newReceiver(tb testing.TB) *receiver {
	tb.Helper()
	webhookReceiver := &receiver{status: 200}
	webhookReceiver.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		webhookReceiver.mu.Lock()
		defer webhookReceiver.mu.Unlock()
		webhookReceiver.bodies = append(webhookReceiver.bodies, b)
		webhookReceiver.sigs = append(webhookReceiver.sigs, r.Header.Get(webhook.SignatureHeader))
		webhookReceiver.ids = append(webhookReceiver.ids, r.Header.Get(webhook.EventIDHeader))
		w.WriteHeader(webhookReceiver.status)
	}))
	tb.Cleanup(webhookReceiver.srv.Close)
	return webhookReceiver
}

type env struct {
	h      *hook.Handler
	res    *fakeResolver
	ing    *fakeIngester
	clamd  *clamavtest.Server
	rcv    *receiver
	store  *attach.Memory
	clk    *clock.Manual
	logs   *bytes.Buffer
	reader *sdkmetric.ManualReader
}

func newEnv(tb testing.TB, mod func(*hook.Options)) *env {
	tb.Helper()
	testEnv := &env{
		res: &fakeResolver{kinds: map[string]*corev1.ResolveRecipientResponse{}}, ing: &fakeIngester{resp: corev1.IngestOutcome_INGEST_OUTCOME_STORED},
		clamd: clamavtest.New(tb), rcv: newReceiver(tb), clk: clock.NewManual(fixedNow), logs: &bytes.Buffer{},
		reader: sdkmetric.NewManualReader(),
	}
	testEnv.store = &attach.Memory{BaseURL: "https://files.example", Now: testEnv.clk.Now}
	testEnv.res.kinds["ana@a.test"] = &corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_MAILBOX, OrgId: orgID, DomainId: "dom_a", MailboxId: "mbx_ana"}
	testEnv.res.kinds["ana+news@a.test"] = &corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_MAILBOX, OrgId: orgID, DomainId: "dom_a", MailboxId: "mbx_ana"}
	testEnv.res.kinds["bo@a.test"] = &corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_MAILBOX, OrgId: orgID, DomainId: "dom_a", MailboxId: "mbx_bo"}
	testEnv.res.kinds["eve@b.test"] = &corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_MAILBOX, OrgId: otherOrgID, DomainId: "dom_b", MailboxId: "mbx_eve"}
	testEnv.res.kinds["sales@a.test"] = &corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_ALIAS, OrgId: orgID, DomainId: "dom_a"}
	testEnv.res.kinds["support@a.test"] = &corev1.ResolveRecipientResponse{
		Kind: corev1.RecipientKind_RECIPIENT_KIND_ROUTE, OrgId: orgID, DomainId: "dom_a",
		Route: &corev1.RouteTarget{RouteId: "rte_1", WebhookUrl: testEnv.rcv.srv.URL + "/hook", SigningSecret: routeSec, StripReplies: true},
	}
	opts := hook.Options{
		Resolver: testEnv.res, Ingester: testEnv.ing,
		Scanner:         &clamav.Client{Addr: testEnv.clamd.Addr, Timeout: 2 * time.Second},
		Poster:          route.New(route.Config{Policy: netguard.Policy{AllowPrivate: true}, AllowHTTP: true, Now: testEnv.clk.Now}),
		Attachments:     testEnv.store,
		Secret:          secret,
		PreviousSecret:  previous,
		ReportAddresses: reports.NewAddresses([]string{"reports.example"}),
		MaxMessageBytes: 1 << 20,
		Clock:           testEnv.clk,
		Logger:          slog.New(slog.NewJSONHandler(testEnv.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Meter:           sdkmetric.NewMeterProvider(sdkmetric.WithReader(testEnv.reader)).Meter("t"),
	}
	if mod != nil {
		mod(&opts)
	}
	h, err := hook.New(opts)
	require.NoError(tb, err)
	testEnv.h = h
	return testEnv
}

type answer struct {
	Action   string `json:"action"`
	Response *struct {
		Status   int    `json:"status"`
		Enhanced string `json:"enhanced_status"`
	} `json:"response"`
	Modifications []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"modifications"`
}

func (a answer) status() int {
	if a.Response == nil {
		return 0
	}
	return a.Response.Status
}

func (a answer) deleted() []string {
	var out []string
	for _, m := range a.Modifications {
		if m.Type == "deleteRecipient" {
			out = append(out, m.Value)
		}
	}
	return out
}

func (e *env) post(t *testing.T, body any, auth string) (*httptest.ResponseRecorder, answer) {
	t.Helper()
	var b []byte
	switch v := body.(type) {
	case string:
		b = []byte(v)
	default:
		var err error
		b, err = json.Marshal(v)
		require.NoError(t, err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, hook.Path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	var a answer
	if rec.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &a))
	}
	return rec, a
}

func (e *env) call(t *testing.T, body any) answer {
	t.Helper()
	rec, a := e.post(t, body, "Bearer "+secret)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return a
}

func rcptReq(to ...string) map[string]any {
	rcpts := make([]map[string]any, 0, len(to))
	for _, a := range to {
		rcpts = append(rcpts, map[string]any{"address": a})
	}
	return map[string]any{
		"context":  map[string]any{"stage": "rcpt", "sasl": nil, "client": map[string]any{"ip": "192.0.2.1"}},
		"envelope": map[string]any{"from": map[string]any{"address": "bob@sender.test"}, "to": rcpts},
	}
}

const mime = "From: Bob <bob@sender.test>\r\nTo: support@a.test, Ana <ana@a.test>\r\nSubject: Secret plans\r\n" +
	"Message-ID: <m1@sender.test>\r\nAuthentication-Results: mx.a.test; dkim=pass\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nThanks!\r\n\r\nOn Mon, Ana wrote:\r\n> old\r\n" +
	"--b\r\nContent-Type: text/html\r\n\r\n<p onclick=x>Hi<script>evil()</script></p>\r\n" +
	"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"a.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
	"JVBERi0xLjQK\r\n--b--\r\n"

func dataReq(raw string, to ...string) map[string]any {
	r := rcptReq(to...)
	r["context"] = map[string]any{"stage": "data"}
	r["message"] = map[string]any{"headers": [][]string{}, "serverHeaders": [][]string{}, "contents": raw, "size": len(raw)}
	return r
}

func TestRequestValidation(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, hook.Path, nil)
	rec := httptest.NewRecorder()
	testEnv.h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	for _, auth := range []string{"", "Bearer wrong-secret-0123456789abcdef0123456789", "Basic " + base64.StdEncoding.EncodeToString([]byte("u:nope"))} {
		rec, _ := testEnv.post(t, rcptReq("ana@a.test"), auth)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	}
	for _, auth := range []string{"Bearer " + previous, "Basic " + base64.StdEncoding.EncodeToString([]byte("stalwart:"+secret))} {
		rec, a := testEnv.post(t, rcptReq("ana@a.test"), auth)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "accept", a.Action)
	}

	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, hook.Path, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	testEnv.h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	for _, body := range []string{`{`, `{} {}`, `{"context":{"stage":"rcpt"},"envelope":{"to":[]}}`, `{"context":{"stage":"data"},"envelope":{"to":[{"address":"a@b"}]}}`} {
		rec, _ := testEnv.post(t, body, "Bearer "+secret)
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
	}
	huge := `{"x":"` + strings.Repeat("a", 4<<20) + `"}`
	rec, _ = testEnv.post(t, huge, "Bearer "+secret)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	a := testEnv.call(t, map[string]any{"context": map[string]any{"stage": "ehlo"}})
	assert.Equal(t, "accept", a.Action)
}

func TestRcpt(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	cases := []struct {
		to       string
		action   string
		status   int
		enhanced string
	}{
		{reportAddr, "accept", 0, ""},
		{"ana@a.test", "accept", 0, ""},
		{"SALES@a.test", "accept", 0, ""},
		{"support@a.test", "accept", 0, ""},
		{"nobody@a.test", "reject", 550, "5.1.1"},
		{"not-an-address", "reject", 550, "5.1.1"},
	}
	for _, c := range cases {
		a := testEnv.call(t, rcptReq("first@a.test", c.to))
		assert.Equal(t, c.action, a.Action, c.to)
		assert.Equal(t, c.status, a.status(), c.to)
		if c.enhanced != "" {
			assert.Equal(t, c.enhanced, a.Response.Enhanced)
		}
	}
	assert.Equal(t, 4, testEnv.res.count(), "report and malformed addresses never reach the core")

	testEnv.call(t, rcptReq("ana@a.test"))
	assert.Equal(t, 4, testEnv.res.count(), "cached")
	testEnv.clk.Advance(31 * time.Second)
	testEnv.call(t, rcptReq("ana@a.test"))
	assert.Equal(t, 5, testEnv.res.count(), "expired")

	testEnv.res.mu.Lock()
	testEnv.res.err = connect.NewError(connect.CodeUnavailable, errors.New("down"))
	testEnv.res.mu.Unlock()
	a := testEnv.call(t, rcptReq("bo@a.test"))
	assert.Equal(t, 451, a.status())
	assert.Equal(t, "4.3.0", a.Response.Enhanced)

	testEnv.res.mu.Lock()
	testEnv.res.err = connect.NewError(connect.CodeInvalidArgument, errors.New("bad"))
	testEnv.res.mu.Unlock()
	a = testEnv.call(t, rcptReq("weird@a.test"))
	assert.Equal(t, 550, a.status())
	assert.NotContains(t, testEnv.logs.String(), "bo@a.test")
}

func TestCacheIsBounded(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(o *hook.Options) { o.CacheSize = 3 })
	for _, a := range []string{"a@a.test", "b@a.test", "c@a.test", "d@a.test", "e@a.test"} {
		e.call(t, rcptReq(a))
	}
	e.clk.Advance(time.Minute)
	e.call(t, rcptReq("f@a.test"))
	assert.Equal(t, 6, e.res.count())
}

func TestDataRouteDelivered(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	a := testEnv.call(t, dataReq(mime, "support@a.test", "ana@a.test"))
	assert.Equal(t, "accept", a.Action)
	assert.Equal(t, []string{"support@a.test"}, a.deleted())
	assert.Contains(t, a.Modifications, struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Value string `json:"value"`
	}{"addHeader", "X-Concord-Inbox", "scanned"})

	require.Len(t, testEnv.rcv.bodies, 1)
	body := testEnv.rcv.bodies[0]
	require.NoError(t, webhook.Verify([]byte(routeSec), testEnv.rcv.sigs[0], body, fixedNow, time.Minute))
	var event struct {
		Data struct {
			RouteID     string            `json:"route_id"`
			DomainID    string            `json:"domain_id"`
			Envelope    map[string]string `json:"envelope"`
			From        []string          `json:"from"`
			To          []string          `json:"to"`
			Cc          []string          `json:"cc"`
			Subject     string            `json:"subject"`
			Text        string            `json:"text"`
			HTML        string            `json:"html"`
			Stripped    *string           `json:"stripped_text"`
			AuthResults string            `json:"authentication_results"`
			MessageID   string            `json:"message_id"`
			Attachments []struct {
				Filename string `json:"filename"`
				URL      string `json:"url"`
				SHA256   string `json:"sha256"`
				Expires  string `json:"url_expires_at"`
			} `json:"attachments"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &event))
	var top map[string]any
	require.NoError(t, json.Unmarshal(body, &top))
	assert.Equal(t, hook.EventType, top["type"])
	assert.Equal(t, hook.EventVersion, top["version"])
	assert.Equal(t, testEnv.rcv.ids[0], top["id"])
	assert.Equal(t, "2026-12-01T10:00:00Z", top["created_at"])
	data := event.Data
	assert.Equal(t, "rte_1", data.RouteID)
	assert.Equal(t, "dom_a", data.DomainID)
	assert.Equal(t, map[string]string{"from": "bob@sender.test", "to": "support@a.test"}, data.Envelope)
	assert.Equal(t, []string{"bob@sender.test"}, data.From)
	assert.Equal(t, []string{"support@a.test", "ana@a.test"}, data.To)
	assert.Equal(t, []string{}, data.Cc)
	assert.Equal(t, "Secret plans", data.Subject)
	assert.Contains(t, data.Text, "Thanks!")
	require.NotNil(t, data.Stripped)
	assert.Equal(t, "Thanks!", strings.TrimSpace(*data.Stripped))
	assert.NotContains(t, data.HTML, "script")
	assert.NotContains(t, data.HTML, "onclick")
	assert.Equal(t, "mx.a.test; dkim=pass", data.AuthResults)
	require.Len(t, data.Attachments, 1)
	assert.Equal(t, "a.pdf", data.Attachments[0].Filename)
	assert.True(t, strings.HasPrefix(data.Attachments[0].URL, "https://files.example/inbound/"+orgID+"/"))
	assert.Equal(t, "2026-12-01T10:15:00Z", data.Attachments[0].Expires)

	// A retry posts the same event ID.
	testEnv.call(t, dataReq(mime, "support@a.test", "ana@a.test"))
	assert.Equal(t, testEnv.rcv.ids[0], testEnv.rcv.ids[1])

	logs := testEnv.logs.String()
	for _, leak := range []string{"support@a.test", "ana@a.test", "bob@", "Secret plans", routeSec, testEnv.rcv.srv.URL} {
		assert.NotContains(t, logs, leak)
	}
}

func TestDataRouteOnlyIsDiscarded(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.res.kinds["support@a.test"].Route.StripReplies = false
	plain := "Subject: hi\r\n\r\nhello"
	a := e.call(t, dataReq(plain, "support@a.test"))
	assert.Equal(t, "discard", a.Action)
	require.Len(t, e.rcv.bodies, 1)
	assert.NotContains(t, string(e.rcv.bodies[0]), "stripped_text")
}

func TestDataFailures(t *testing.T) {
	t.Parallel()
	t.Run("too large", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		r := dataReq("x", "ana@a.test")
		r["message"].(map[string]any)["size"] = 2 << 20
		a := e.call(t, r)
		assert.Equal(t, 552, a.status())
		assert.Equal(t, "5.3.4", a.Response.Enhanced)
	})
	t.Run("scanner down", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.clamd.SetMode(clamavtest.Error)
		a := e.call(t, dataReq(mime, "ana@a.test"))
		assert.Equal(t, 451, a.status())
	})
	t.Run("route receiver fails", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.rcv.status = 500
		a := e.call(t, dataReq(mime, "support@a.test", "ana@a.test"))
		assert.Equal(t, 451, a.status())
	})
	t.Run("route blocked", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(o *hook.Options) { o.Poster = route.New(route.Config{}) })
		a := e.call(t, dataReq(mime, "support@a.test"))
		assert.Equal(t, 451, a.status())
		assert.Empty(t, e.rcv.bodies)
	})
	t.Run("attachment store fails", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.store.Err = errors.New("s3 down")
		a := e.call(t, dataReq(mime, "support@a.test"))
		assert.Equal(t, 451, a.status())
		assert.Empty(t, e.rcv.bodies)
	})
	t.Run("resolve fails", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.res.err = connect.NewError(connect.CodeDeadlineExceeded, errors.New("slow"))
		a := e.call(t, dataReq(mime, "ana@a.test"))
		assert.Equal(t, 451, a.status())
	})
}

func TestVirus(t *testing.T) {
	t.Parallel()
	infected := "Subject: x\r\n\r\n" + clamavtest.EICAR
	t.Run("reject", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		a := e.call(t, dataReq(infected, "ana@a.test", "support@a.test"))
		assert.Equal(t, "reject", a.Action)
		assert.Equal(t, 554, a.status())
		assert.Equal(t, "5.7.1", a.Response.Enhanced)
		assert.Empty(t, e.rcv.bodies)
	})
	t.Run("quarantine", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(o *hook.Options) { o.VirusAction = hook.VirusQuarantine })
		a := e.call(t, dataReq(infected, "ana@a.test", "support@a.test", reportAddr))
		assert.Equal(t, "quarantine", a.Action)
		assert.ElementsMatch(t, []string{reportAddr}, a.deleted(), "route recipients are not resolved when infected")
		assert.Empty(t, e.rcv.bodies)
		assert.Empty(t, e.ing.got)
		assert.Zero(t, e.res.count())
		a = e.call(t, dataReq(infected, reportAddr))
		assert.Equal(t, "discard", a.Action)
	})
}

func TestReports(t *testing.T) {
	t.Parallel()
	report := "Subject: Report\r\nContent-Type: text/xml\r\n\r\n<feedback/>"
	testEnv := newEnv(t, nil)
	reply := testEnv.call(t, dataReq(report, reportAddr))
	assert.Equal(t, "discard", reply.Action)
	require.Len(t, testEnv.ing.got, 1)
	assert.Equal(t, reportAddr, testEnv.ing.got[0].GetRecipient())

	reply = testEnv.call(t, dataReq(report, reportAddr, "ana@a.test"))
	assert.Equal(t, "accept", reply.Action)
	assert.Equal(t, []string{reportAddr}, reply.deleted())

	testEnv.ing.err = connect.NewError(connect.CodeInvalidArgument, errors.New("bad"))
	reply = testEnv.call(t, dataReq(report, reportAddr))
	assert.Equal(t, "discard", reply.Action, "a malformed report is dropped, not retried")

	testEnv.ing.err = connect.NewError(connect.CodeUnavailable, errors.New("down"))
	reply = testEnv.call(t, dataReq(report, reportAddr))
	assert.Equal(t, 451, reply.status())

	var rm metricdata.ResourceMetrics
	require.NoError(t, testEnv.reader.Collect(t.Context(), &rm))
	names := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names[m.Name] = true
		}
	}
	assert.True(t, names["concord_inbox_reports_forwarded_total"])
	assert.True(t, names["concord_inbox_hook_verdicts_total"])
}

func TestHeadersAreRebuilt(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	r := dataReq("hello body", "support@a.test")
	r["message"].(map[string]any)["headers"] = [][]string{{"Subject", " Rebuilt\r\n"}, {"Message-ID", " <r@x>"}, {"bad"}}
	testEnv.call(t, r)
	require.Len(t, testEnv.rcv.bodies, 1)
	assert.Contains(t, string(testEnv.rcv.bodies[0]), `"subject":"Rebuilt"`)
	assert.Contains(t, string(testEnv.rcv.bodies[0]), `"text":"hello body"`)

	// Contents that already carry the headers are used as they are.
	r = dataReq("Subject: Inline\r\n\r\nbody", "support@a.test")
	r["message"].(map[string]any)["headers"] = [][]string{{"subject", " Inline\r\n"}}
	testEnv.call(t, r)
	assert.Contains(t, string(testEnv.rcv.bodies[1]), `"subject":"Inline"`)
}

func TestNew(t *testing.T) {
	t.Parallel()
	base := func() hook.Options {
		return hook.Options{
			Resolver: &fakeResolver{}, Ingester: &fakeIngester{}, Scanner: &clamav.Client{}, Poster: route.New(route.Config{}),
			Secret: secret,
		}
	}
	_, err := hook.New(base())
	require.NoError(t, err)
	for _, mod := range []func(*hook.Options){
		func(o *hook.Options) { o.Resolver = nil },
		func(o *hook.Options) { o.Secret = "short" },
		func(o *hook.Options) { o.PreviousSecret = "short" },
		func(o *hook.Options) { o.VirusAction = "ignore" },
	} {
		o := base()
		mod(&o)
		_, err := hook.New(o)
		require.Error(t, err)
	}
}

func TestRedact(t *testing.T) {
	t.Parallel()
	r := hook.Redact("Ana@A.test")
	assert.True(t, strings.HasSuffix(r, "@a.test"))
	assert.NotContains(t, strings.ToLower(r), "ana")
	assert.Equal(t, r, hook.Redact("ana@a.test"))
	assert.Len(t, hook.Redact("noat"), 8)

	// A domain that is not a plain hostname is a digest, never raw bytes.
	for _, d := range []string{"a.test\n{\"level\":\"ERROR\"}", "a test", "[192.0.2.1]", "", strings.Repeat("a", 254)} {
		got := hook.Redact("ana@" + d)
		assert.Regexp(t, `^[0-9a-f]{8}@[0-9a-f]{8}$`, got, "domain %q", d)
	}
}

// Stalwart 0.11 skips the RCPT hook, so unknown addresses on a catch-all
// sink domain reach DATA: they are removed, or the message is refused when
// no recipient is known.
func TestDataUnknownRecipients(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	a := e.call(t, dataReq(mime, "ana@a.test", "ghost@a.test"))
	assert.Equal(t, "accept", a.Action)
	assert.Equal(t, []string{"ghost@a.test"}, a.deleted())

	a = e.call(t, dataReq(mime, "ghost@a.test", "nobody@a.test"))
	assert.Equal(t, "reject", a.Action)
	assert.Equal(t, 550, a.status())
	assert.Equal(t, "5.1.1", a.Response.Enhanced)
	assert.Empty(t, e.rcv.bodies)
}
