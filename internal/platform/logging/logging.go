// Package logging builds the structured logger used by every Concord binary.
//
// Loggers are JSON (log/slog) and are always wrapped in a redacting handler, so
// secrets, credentials, message content and other sensitive values never reach
// log storage even if a caller logs them by mistake. Trace and span IDs from
// the context are added to each record. There is no global logger: construct
// one in main and pass it down explicitly.
package logging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// Redacted replaces the value of every sensitive attribute.
const Redacted = "[REDACTED]"

// Options configures New.
type Options struct {
	// Level is the minimum level logged.
	Level slog.Leveler
	// Service, Version and Env are attached to every record when non-empty.
	Service string
	Version string
	Env     string
	// AddSource adds the source file and line to records.
	AddSource bool
}

// New returns a JSON logger writing to w with redaction and trace correlation.
func New(w io.Writer, opts Options) *slog.Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: opts.Level, AddSource: opts.AddSource})
	l := slog.New(NewRedactingHandler(h))
	var attrs []any
	if opts.Service != "" {
		attrs = append(attrs, slog.String("service", opts.Service))
	}
	if opts.Version != "" {
		attrs = append(attrs, slog.String("version", opts.Version))
	}
	if opts.Env != "" {
		attrs = append(attrs, slog.String("env", opts.Env))
	}
	if len(attrs) > 0 {
		l = l.With(attrs...)
	}
	return l
}

// Discard returns a logger that drops every record. Useful in tests.
func Discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// sensitiveKeys are matched case-insensitively against the full attribute key.
var sensitiveKeys = map[string]struct{}{
	"authorization": {},
	"password":      {},
	"secret":        {},
	"token":         {},
	"api_key":       {},
	"apikey":        {},
	"dkim":          {},
	"subject":       {},
	"body":          {},
	"html":          {},
	"text":          {},
	"cookie":        {},
	"set-cookie":    {},
}

// sensitiveSuffixes are matched case-insensitively against the end of the key.
var sensitiveSuffixes = []string{"_secret", "_token", "_password", "_api_key"}

// IsSensitiveKey reports whether values logged under key are redacted.
func IsSensitiveKey(key string) bool {
	k := strings.ToLower(key)
	if _, ok := sensitiveKeys[k]; ok {
		return true
	}
	for _, s := range sensitiveSuffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return false
}

// RedactingHandler wraps another handler and redacts sensitive attributes,
// including attributes nested in groups and values produced by LogValuers.
type RedactingHandler struct {
	inner slog.Handler
}

// NewRedactingHandler wraps inner.
func NewRedactingHandler(inner slog.Handler) *RedactingHandler {
	return &RedactingHandler{inner: inner}
}

// Enabled reports whether the inner handler handles level.
func (h *RedactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

// Handle redacts the record's attributes, adds trace correlation and forwards
// the record.
func (h *RedactingHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redact(a))
		return true
	})
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		out.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.inner.Handle(ctx, out) //nolint:wrapcheck // handler chain: errors are passed through unchanged
}

// WithAttrs returns a handler whose pre-set attributes are redacted.
func (h *RedactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	red := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		red[i] = redact(a)
	}
	return &RedactingHandler{inner: h.inner.WithAttrs(red)}
}

// WithGroup returns a handler that nests attributes under name.
func (h *RedactingHandler) WithGroup(name string) slog.Handler {
	return &RedactingHandler{inner: h.inner.WithGroup(name)}
}

func redact(a slog.Attr) slog.Attr {
	if IsSensitiveKey(a.Key) {
		return slog.String(a.Key, Redacted)
	}
	v := a.Value.Resolve()
	if v.Kind() != slog.KindGroup {
		return slog.Attr{Key: a.Key, Value: v}
	}
	group := v.Group()
	red := make([]slog.Attr, len(group))
	for i, g := range group {
		red[i] = redact(g)
	}
	return slog.Attr{Key: a.Key, Value: slog.GroupValue(red...)}
}

// RedactEmail returns a log-safe form of an e-mail address:
// "<first 12 hex chars of sha256(lowercased address)>@<lowercased domain>".
// The same address always maps to the same token, so logs stay correlatable
// without storing the local part. Input without a domain yields
// "<hash>@invalid".
func RedactEmail(addr string) string {
	norm := strings.ToLower(strings.TrimSpace(addr))
	sum := sha256.Sum256([]byte(norm))
	prefix := hex.EncodeToString(sum[:6])
	at := strings.LastIndexByte(norm, '@')
	if at < 0 || at == len(norm)-1 {
		return prefix + "@invalid"
	}
	return prefix + "@" + norm[at+1:]
}
