package mailq_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

func TestConnConfigValidate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cfg  mailq.ConnConfig
		prod bool
		ok   bool
	}{
		{mailq.ConnConfig{URL: "nats://nats:4222"}, false, true},
		{mailq.ConnConfig{URL: "nats://a:4222, tls://b:4222"}, false, true},
		{mailq.ConnConfig{URL: ""}, false, false},
		{mailq.ConnConfig{URL: "http://nats:4222"}, false, false},
		{mailq.ConnConfig{URL: "nats://"}, false, false},
		{mailq.ConnConfig{URL: "nats://nats:4222"}, true, false},
		{mailq.ConnConfig{URL: "tls://u:secret@nats:4222"}, true, true},
		{mailq.ConnConfig{URL: "tls://nats:4222", CredsFile: "/run/nats.creds"}, true, true},
	}
	for _, c := range cases {
		err := c.cfg.Validate(c.prod)
		if c.ok {
			require.NoError(t, err, c.cfg.URL)
		} else {
			require.Error(t, err, c.cfg.URL)
			assert.NotContains(t, err.Error(), "secret")
		}
	}
}

func TestConnectReadyDrain(t *testing.T) {
	t.Parallel()
	s := natstest.Start(t)
	nc, err := mailq.Connect(mailq.ConnConfig{URL: s.ClientURL(), Name: "test"}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.Eventually(t, nc.IsConnected, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, mailq.Ready(nc))
	require.NoError(t, mailq.Drain(t.Context(), nc))
	require.Error(t, mailq.Ready(nc))
	require.NoError(t, mailq.Drain(t.Context(), nc), "closed is a no-op")
	require.Error(t, mailq.Ready(nil))
}

func TestConnectUnreachableRetriesInBackground(t *testing.T) {
	t.Parallel()
	nc, err := mailq.Connect(mailq.ConnConfig{URL: "nats://u:secret@127.0.0.1:1", ConnectTimeout: 100 * time.Millisecond},
		slog.New(slog.DiscardHandler))
	require.NoError(t, err, "an unreachable server does not fail Connect")
	require.Error(t, mailq.Ready(nc))
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_ = mailq.Drain(ctx, nc)
	nc.Close()
}

func TestConnectBadCredsFileRedacted(t *testing.T) {
	t.Parallel()
	_, err := mailq.Connect(mailq.ConnConfig{URL: "nats://u:secret@127.0.0.1:1", CredsFile: "/does/not/exist"},
		slog.New(slog.DiscardHandler))
	if err != nil {
		assert.NotContains(t, err.Error(), "secret")
	}
}

func TestTracePropagation(t *testing.T) { //nolint:paralleltest // sets the global propagator
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })

	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(t.Context(), sc)
	h := nats.Header{}
	mailq.InjectTrace(ctx, h)
	got := trace.SpanContextFromContext(mailq.ExtractTrace(t.Context(), h))
	assert.Equal(t, tid, got.TraceID())
	assert.Equal(t, sid, got.SpanID())
}
