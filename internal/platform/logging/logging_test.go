package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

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
	h := l.Handler().
		WithAttrs([]slog.Attr{slog.String("api_key", "concord_live_x"), slog.String("org_id", "org_1")}).
		WithGroup("req")
	r := slog.NewRecord(time.Now(), slog.LevelInfo, "call", 0)
	r.AddAttrs(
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
	require.NoError(t, h.Handle(t.Context(), r))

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
		"authorization": true, "AUTHORIZATION": true, "token": true, "x_token": true,
		"tokens": false, "message_id": false, "org_id": false, "subject_sha256": false,
		"texture": false, "api_key": true, "ApiKey": true, "session_secret": true,
	}
	for k, want := range cases {
		assert.Equal(t, want, logging.IsSensitiveKey(k), k)
	}
}

func TestTraceCorrelation(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := logging.New(&buf, logging.Options{Level: slog.LevelInfo})
	tid, err := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex("0102030405060708")
	require.NoError(t, err)
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	l.InfoContext(ctx, "traced")
	m := decode(t, &buf)
	assert.Equal(t, "0102030405060708090a0b0c0d0e0f10", m["trace_id"])
	assert.Equal(t, "0102030405060708", m["span_id"])

	buf.Reset()
	l.InfoContext(t.Context(), "untraced")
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
