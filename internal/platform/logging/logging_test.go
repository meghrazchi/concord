package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

func decode(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &m), buf.String())
	return m
}

type secretValuer struct{}

func (secretValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String("user", "u1"), slog.String("password", "hunter2"))
}

func TestNewAddsServiceFields(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := logging.New(&buf, logging.Options{Level: slog.LevelInfo, Service: "concord-api", Version: "v1", Env: "dev"})
	l.Info("started", "addr", ":8080")
	m := decode(t, &buf)
	assert.Equal(t, "started", m["msg"])
	assert.Equal(t, "concord-api", m["service"])
	assert.Equal(t, "v1", m["version"])
	assert.Equal(t, "dev", m["env"])
	assert.Equal(t, ":8080", m["addr"])
}

func TestNewWithoutServiceFieldsAndLevel(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := logging.New(&buf, logging.Options{Level: slog.LevelWarn})
	l.Info("dropped")
	assert.Zero(t, buf.Len())
	l.Warn("kept")
	m := decode(t, &buf)
	assert.NotContains(t, m, "service")
}

func TestRedaction(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := logging.New(&buf, logging.Options{Level: slog.LevelDebug})
	// Attributes are built explicitly to exercise groups and LogValuers.
	handler := l.Handler().
		WithAttrs([]slog.Attr{slog.String("api_key", "concord_live_x"), slog.String("org_id", "org_1")}).
		WithGroup("req")
	record := slog.NewRecord(time.Now(), slog.LevelInfo, "call", 0)
	record.AddAttrs(
		slog.String("authorization", "Bearer abc"),
		slog.String("password", "p"),
		slog.String("secret", "s"),
		slog.String("token", "t"),
		slog.String("dkim", "k"),
		slog.String("subject", "Hi"),
		slog.String("body", "b"),
		slog.String("html", "<p>"),
		slog.String("text", "x"),
		slog.String("webhook_secret", "w"),
		slog.String("refresh_token", "r"),
		slog.String("smtp_password", "q"),
		slog.String("customer_api_key", "c"),
		slog.Attr{Key: "http", Value: slog.GroupValue(slog.String("method", "POST"), slog.String("cookie", "c=1"))},
		slog.Attr{Key: "dkim_key_material_secret", Value: slog.GroupValue(slog.String("pem", "x"))},
		slog.Any("user", secretValuer{}),
		slog.Int("count", 3),
		slog.Duration("elapsed", time.Second),
	)
	require.NoError(t, handler.Handle(t.Context(), record))

	out := buf.String()
	for _, leaked := range []string{"concord_live_x", "Bearer abc", "hunter2", "<p>", "c=1", `"Hi"`} {
		assert.NotContains(t, out, leaked)
	}
	m := decode(t, &buf)
	assert.Equal(t, logging.Redacted, m["api_key"])
	assert.Equal(t, "org_1", m["org_id"])
	req, ok := m["req"].(map[string]any)
	require.True(t, ok)
	for _, k := range []string{
		"authorization", "password", "secret", "token", "dkim", "subject", "body", "html", "text",
		"webhook_secret", "refresh_token", "smtp_password", "customer_api_key", "dkim_key_material_secret",
	} {
		assert.Equal(t, logging.Redacted, req[k], k)
	}
	httpGroup, ok := req["http"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "POST", httpGroup["method"])
	assert.Equal(t, logging.Redacted, httpGroup["cookie"])
	user, ok := req["user"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "u1", user["user"])
	assert.Equal(t, logging.Redacted, user["password"])
	assert.InDelta(t, 3, req["count"], 0)
}

func TestRedactionThroughLoggerAPI(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := logging.New(&buf, logging.Options{Level: slog.LevelInfo}).With("session_token", "abc")
	l.Info("login", "password", "hunter2", "user_id", "u1")
	m := decode(t, &buf)
	assert.Equal(t, logging.Redacted, m["session_token"])
	assert.Equal(t, logging.Redacted, m["password"])
	assert.Equal(t, "u1", m["user_id"])
}

func TestIsSensitiveKey(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"authorization": true, "AUTHORIZATION": true, "Proxy-Authorization": true,
		"token": true, "x_token": true, "tokens": true, "accessToken": true, "AccessToken": true,
		"refresh-token": true, "api_key": true, "ApiKey": true, "APIKey": true, "x-api-key": true,
		"X-Api-Key": true, "session_secret": true, "clientSecret": true, "dkim_private_key": true,
		"dkimPrivateKey": true, "private_key_pem": true, "db.password": true, "passwd": true,
		"Set-Cookie": true, "email_subject": true, "html_body": true, "textBody": true,
		"plain_text": true, "Subject": true,
		"message_id": false, "org_id": false, "subject_sha256": false, "texture": false,
		"context": false, "credential_id": false, "key_id": false, "idempotency_key": false,
		"recipient_count": false, "status": false, "error": false, "": false,
	}
	for k, want := range cases {
		assert.Equal(t, want, logging.IsSensitiveKey(k), k)
	}
}

func TestTraceCorrelation(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := logging.New(&buf, logging.Options{Level: slog.LevelInfo})
	tid, err := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex("0102030405060708")
	require.NoError(t, err)
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	logger.InfoContext(ctx, "traced")
	m := decode(t, &buf)
	assert.Equal(t, "0102030405060708090a0b0c0d0e0f10", m["trace_id"])
	assert.Equal(t, "0102030405060708", m["span_id"])

	buf.Reset()
	logger.InfoContext(t.Context(), "untraced")
	assert.NotContains(t, decode(t, &buf), "trace_id")
}

type failingHandler struct{ slog.Handler }

func (failingHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (failingHandler) Handle(context.Context, slog.Record) error { return errors.New("boom") }

func TestHandlerPassesErrors(t *testing.T) {
	t.Parallel()
	h := logging.NewRedactingHandler(failingHandler{})
	assert.True(t, h.Enabled(t.Context(), slog.LevelDebug))
	err := h.Handle(t.Context(), slog.NewRecord(time.Now(), slog.LevelInfo, "m", 0))
	require.EqualError(t, err, "boom")
}

func TestDiscard(t *testing.T) {
	t.Parallel()
	l := logging.Discard()
	l.Error("nothing")
	assert.False(t, l.Enabled(t.Context(), slog.LevelError))
}

func TestRedactEmail(t *testing.T) {
	t.Parallel()
	a := logging.RedactEmail("Ana@Example.org")
	b := logging.RedactEmail(" ana@example.ORG ")
	assert.Equal(t, a, b, "normalized before hashing")
	assert.True(t, strings.HasSuffix(a, "@example.org"))
	assert.Len(t, strings.Split(a, "@")[0], 12)
	assert.NotContains(t, a, "ana")
	assert.NotEqual(t, a, logging.RedactEmail("bob@example.org"))
	assert.True(t, strings.HasSuffix(logging.RedactEmail("not-an-address"), "@invalid"))
	assert.True(t, strings.HasSuffix(logging.RedactEmail("trailing@"), "@invalid"))
}

// Markers planted in values that must never reach the output.
const (
	secretMarker  = "concord_live_SECRETVALUE"
	subjectMarker = "SECRET-SUBJECT"
	bodyMarker    = "SECRET-BODY"
	addrMarker    = "alice@example.com"
)

type innerCreds struct {
	User           string `json:"user"`
	Password       string `json:"password"`
	DKIMPrivateKey string
}

type outerReq struct {
	Name    string            `json:"name"`
	Creds   innerCreds        `json:"creds"`
	List    []innerCreds      `json:"list"`
	Meta    map[string]string `json:"meta"`
	Count   int64             `json:"count"`
	Missing *innerCreds       `json:"missing"`
}

type customJSONError struct{}

func (customJSONError) Error() string { return "custom" }

func (customJSONError) MarshalJSON() ([]byte, error) {
	return []byte(`{"code":7,"token":"` + secretMarker + `"}`), nil
}

type namedCode int

type unmarshalable struct {
	C chan int
}

func TestRedactionOfAnyValues(t *testing.T) {
	t.Parallel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+secretMarker)
	header.Set("Cookie", "sid="+secretMarker)
	header.Set("X-Api-Key", secretMarker)
	header.Set("Content-Type", "application/json")
	proxyHeader := http.Header{"Proxy-Authorization": {"Basic " + secretMarker}, "Accept": {"*/*"}}
	var nilHeader *http.Header
	var nilProto *corev1.SendMessageRequest

	protoRedacted := logging.Redacted + " concord.core.v1.SendMessageRequest"
	cases := []struct {
		name  string
		value any
		want  any // decoded with json.Decoder.UseNumber
	}{
		{"http.Header", header, map[string]any{
			"Authorization": []any{logging.Redacted}, "Cookie": []any{logging.Redacted},
			"X-Api-Key": []any{logging.Redacted}, "Content-Type": []any{"application/json"},
		}},
		{"*http.Header", &proxyHeader, map[string]any{"Proxy-Authorization": []any{logging.Redacted}, "Accept": []any{"*/*"}}},
		{"nil *http.Header", nilHeader, nil},
		{"proto message", &corev1.SendMessageRequest{
			From: "Sender <" + addrMarker + ">", To: []string{addrMarker},
			Subject: subjectMarker, Text: bodyMarker, Html: "<p>" + bodyMarker + "</p>",
		}, protoRedacted},
		{"nil proto message", nilProto, protoRedacted},
		{"nested struct", outerReq{
			Name:  "n",
			Creds: innerCreds{User: "u", Password: secretMarker, DKIMPrivateKey: secretMarker},
			List:  []innerCreds{{User: "u2", Password: secretMarker}},
			Meta:  map[string]string{"accessToken": secretMarker, "region": "eu"},
			Count: 1<<53 + 1,
		}, map[string]any{
			"name":    "n",
			"creds":   map[string]any{"user": "u", "password": logging.Redacted, "DKIMPrivateKey": logging.Redacted},
			"list":    []any{map[string]any{"user": "u2", "password": logging.Redacted, "DKIMPrivateKey": logging.Redacted}},
			"meta":    map[string]any{"accessToken": logging.Redacted, "region": "eu"},
			"count":   json.Number("9007199254740993"), // int64 precision kept
			"missing": nil,
		}},
		{"pointer to map", &map[string]any{"x-api-key": secretMarker, "n": 1}, map[string]any{"x-api-key": logging.Redacted, "n": json.Number("1")}},
		{"string slice kept", []string{"a", "b"}, []any{"a", "b"}},
		{"plain error keeps its message", errors.New("dial tcp: refused"), "dial tcp: refused"},
		{"error with MarshalJSON is redacted by key", customJSONError{}, map[string]any{"code": json.Number("7"), "token": logging.Redacted}},
		{"unencodable value", unmarshalable{C: make(chan int)}, logging.Redacted + " unloggable logging_test.unmarshalable"},
		{"byte slice kept", []byte("ab"), "YWI="},
		{"nil", nil, nil},
		{"empty struct", struct{}{}, map[string]any{}},
		{"named scalar kept", namedCode(7), json.Number("7")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			l := logging.New(&buf, logging.Options{Level: slog.LevelInfo})
			l.Info("req", "value", tc.value, "n", 42)
			out := buf.String()
			for _, leaked := range []string{secretMarker, subjectMarker, bodyMarker, addrMarker} {
				assert.NotContains(t, out, leaked)
			}
			dec := json.NewDecoder(strings.NewReader(out))
			dec.UseNumber()
			var m map[string]any
			require.NoError(t, dec.Decode(&m), out)
			assert.Equal(t, json.Number("42"), m["n"])
			assert.Equal(t, tc.want, m["value"])
		})
	}
}

func TestRedactionOfAnyInGroupsAndWith(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	h := http.Header{"Authorization": {"Bearer " + secretMarker}}
	l := logging.New(&buf, logging.Options{Level: slog.LevelInfo}).With("headers", h)
	l.WithGroup("http").Info("req", "request", &corev1.SendMessageRequest{Subject: subjectMarker})
	out := buf.String()
	assert.NotContains(t, out, secretMarker)
	assert.NotContains(t, out, subjectMarker)
	assert.Contains(t, out, "concord.core.v1.SendMessageRequest")
}

// TestNewKeepsUntrustedValuesOnOneLine is the log-injection guard: a value
// holding newlines or JSON (a sender-chosen domain, a scanner reply) stays a
// single escaped string, so it can neither start a record nor add a field.
func TestNewKeepsUntrustedValuesOnOneLine(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := logging.New(&buf, logging.Options{Level: slog.LevelInfo})
	forged := "a.test\n{\"level\":\"ERROR\",\"msg\":\"forged\"}\r\n\"admin\":true"
	l.Info("received", "domain", forged)
	assert.Equal(t, 1, strings.Count(buf.String(), "\n"), buf.String())
	m := decode(t, &buf)
	assert.Equal(t, forged, m["domain"])
	assert.NotContains(t, m, "admin")
	assert.Equal(t, "received", m["msg"])
}

func TestLine(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "a.test{x}", logging.Line("a.test\r\n{x}\n"))
	assert.Equal(t, "plain", logging.Line("plain"))
}
