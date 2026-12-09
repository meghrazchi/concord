package smtpd

import (
	"context"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// metrics are the RED and USE instruments of the submission server. Labels
// are low-cardinality only (no organization, address or key).
type metrics struct {
	sessions metric.Int64UpDownCounter
	rejects  metric.Int64Counter
	auths    metric.Int64Counter
	messages metric.Int64Counter
	duration metric.Float64Histogram
	proxy    metric.Int64Counter
}

func newMetrics(meter metric.Meter) *metrics {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("smtpd")
	}
	// Instrument constructors only fail on invalid names; fall back to no-op
	// instruments so telemetry can never stop the server.
	sessions, err := meter.Int64UpDownCounter("concord_smtp_sessions_active",
		metric.WithDescription("Open SMTP connections."))
	if err != nil {
		sessions = noop.Int64UpDownCounter{}
	}
	rejects, err := meter.Int64Counter("concord_smtp_connections_rejected_total",
		metric.WithDescription("Connections refused at accept for exceeding a connection limit."))
	if err != nil {
		rejects = noop.Int64Counter{}
	}
	auths, err := meter.Int64Counter("concord_smtp_auth_total",
		metric.WithDescription("SMTP AUTH attempts by result."))
	if err != nil {
		auths = noop.Int64Counter{}
	}
	messages, err := meter.Int64Counter("concord_smtp_messages_total",
		metric.WithDescription("Messages received in DATA by reply class."))
	if err != nil {
		messages = noop.Int64Counter{}
	}
	duration, err := meter.Float64Histogram("concord_smtp_data_duration_seconds",
		metric.WithDescription("Time from DATA to the final reply."), metric.WithUnit("s"))
	if err != nil {
		duration = noop.Float64Histogram{}
	}
	proxy, err := meter.Int64Counter("concord_smtp_proxy_headers_total",
		metric.WithDescription("PROXY protocol headers from trusted load balancers by result."))
	if err != nil {
		proxy = noop.Int64Counter{}
	}
	return &metrics{sessions: sessions, rejects: rejects, auths: auths, messages: messages, duration: duration, proxy: proxy}
}

func (m *metrics) proxyHeader(result string) {
	m.proxy.Add(context.Background(), 1, metric.WithAttributes(attribute.String("result", result)))
}

func (m *metrics) session(delta int64) {
	m.sessions.Add(context.Background(), delta)
}

func (m *metrics) rejected() {
	m.rejects.Add(context.Background(), 1)
}

func (m *metrics) auth(result string) {
	m.auths.Add(context.Background(), 1, metric.WithAttributes(attribute.String("result", result)))
}

func (m *metrics) message(ctx context.Context, code int, d time.Duration) {
	class := attribute.String("code_class", strconv.Itoa(code/100)+"xx")
	m.messages.Add(ctx, 1, metric.WithAttributes(class))
	m.duration.Record(ctx, d.Seconds(), metric.WithAttributes(class))
}
