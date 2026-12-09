package mailq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// ConnConfig configures the NATS connection. The URL may carry credentials
// and is never logged.
type ConnConfig struct {
	// URL is one or more comma-separated nats:// or tls:// server URLs.
	URL string
	// CredsFile is an optional NATS credentials file (JWT and NKey seed).
	CredsFile string
	// Name identifies the client in server monitoring (the service name).
	Name string
	// ConnectTimeout bounds one dial; <= 0 means 5s.
	ConnectTimeout time.Duration
}

// Validate checks the URL list. When prod is true the connection must
// authenticate: with a credentials file, or with user information or a
// token in every URL.
func (c ConnConfig) Validate(prod bool) error {
	if strings.TrimSpace(c.URL) == "" {
		return errors.New("is required")
	}
	for raw := range strings.SplitSeq(c.URL, ",") {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || (u.Scheme != "nats" && u.Scheme != "tls") || u.Host == "" {
			// Never echo the value: it may carry a password.
			return errors.New("must be a comma-separated list of nats:// or tls:// URLs")
		}
		if prod && c.CredsFile == "" && u.User == nil {
			return errors.New("must authenticate when CONCORD_ENV=prod (credentials in the URL or CONCORD_NATS_CREDS_FILE)")
		}
	}
	return nil
}

// Connect opens a connection that keeps reconnecting forever. An
// unreachable server does not fail Connect: the connection retries in the
// background and Ready reports it. Connection events are logged without the
// URL.
func Connect(cfg ConnConfig, log *slog.Logger) (*nats.Conn, error) {
	timeout := cfg.ConnectTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	opts := []nats.Option{
		nats.Name(cfg.Name), nats.Timeout(timeout),
		nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1), nats.ReconnectWait(time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				log.Warn("nats disconnected", "error", err)
			}
		}),
		nats.ReconnectHandler(func(*nats.Conn) { log.Info("nats reconnected") }),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			log.Warn("nats async error", "error", err)
		}),
	}
	if cfg.CredsFile != "" {
		opts = append(opts, nats.UserCredentials(cfg.CredsFile))
	}
	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("mailq: connect: %w", errors.New(redact(err.Error(), cfg.URL)))
	}
	return nc, nil
}

// redact removes the URL from a client error message.
func redact(msg, rawURL string) string {
	for raw := range strings.SplitSeq(rawURL, ",") {
		if raw = strings.TrimSpace(raw); raw != "" {
			msg = strings.ReplaceAll(msg, raw, "[nats-url]")
		}
	}
	return msg
}

// Ready returns an error unless nc is connected.
func Ready(nc *nats.Conn) error {
	if nc == nil || !nc.IsConnected() {
		return errors.New("nats not connected")
	}
	return nil
}

// InjectTrace writes the trace context of ctx into h (W3C traceparent).
func InjectTrace(ctx context.Context, h nats.Header) {
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(h))
}

// ExtractTrace returns ctx with the trace context carried by h.
func ExtractTrace(ctx context.Context, h nats.Header) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(h))
}

// Drain drains nc (flushing publishes and pending acks) and waits for it to
// close or ctx to end.
func Drain(ctx context.Context, conn *nats.Conn) error {
	if conn == nil || conn.IsClosed() {
		return nil
	}
	closed := make(chan struct{})
	conn.SetClosedHandler(func(*nats.Conn) { close(closed) })
	if err := conn.Drain(); err != nil {
		conn.Close()
		return fmt.Errorf("mailq: drain: %w", err)
	}
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		conn.Close()
		return fmt.Errorf("mailq: drain: %w", ctx.Err())
	}
}
