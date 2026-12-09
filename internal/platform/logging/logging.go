// Package logging builds the structured logger used by every Concord binary.
//
// Loggers are JSON (log/slog) and are always wrapped in a redacting handler, so
// secrets, credentials, message content and other sensitive values never reach
// log storage even if a caller logs them by mistake. The handler redacts by
// attribute key (see IsSensitiveKey) at every depth: in groups, in LogValuer
// results, and inside structs, maps and slices logged with slog.Any. Proto
// messages are logged as their type name only and sensitive HTTP headers are
// redacted. Values are not inspected, so a secret logged under an innocent
// key ("note", "args") is not caught; use explicit, typed attributes. Trace and span IDs from
// the context are added to each record. There is no global logger: construct
// one in main and pass it down explicitly.
package logging

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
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
	logger := slog.New(NewRedactingHandler(h))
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
		logger = logger.With(attrs...)
	}
	return logger
}

// Discard returns a logger that drops every record. Useful in tests.
func Discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// sensitiveFragments mark a key as sensitive wherever they occur in its
// normalized form ("dkim_private_key", "x_api_key", "access_token").
var sensitiveFragments = []string{
	"secret", "token", "password", "passwd", "passphrase", "private", "dkim",
	"api_key", "apikey", "authorization", "cookie",
}

// contentWords mark message content. They are matched as the whole normalized
// key or its last "_" segment ("subject", "email_subject", "html_body"), so
// derived values such as "subject_sha256" stay visible.
var contentWords = map[string]struct{}{
	"subject": {}, "body": {}, "html": {}, "text": {},
}

// IsSensitiveKey reports whether values logged under key are redacted. Keys
// are normalized first: camelCase and PascalCase are split with "_", "-", "."
// and spaces become "_", and everything is lower-cased, so "accessToken",
// "X-Api-Key" and "dkim.privateKey" are all recognized.
func IsSensitiveKey(key string) bool {
	k := normalizeKey(key)
	for _, f := range sensitiveFragments {
		if strings.Contains(k, f) {
			return true
		}
	}
	last := k
	if i := strings.LastIndexByte(k, '_'); i >= 0 {
		last = k[i+1:]
	}
	_, whole := contentWords[k]
	_, tail := contentWords[last]
	return whole || tail
}

// normalizeKey lower-cases key and separates its words with "_".
func normalizeKey(key string) string {
	var normalized strings.Builder
	normalized.Grow(len(key) + 4)
	prevLower := false
	for _, char := range key {
		switch {
		case unicode.IsUpper(char):
			if prevLower {
				normalized.WriteByte('_')
			}
			normalized.WriteRune(unicode.ToLower(char))
			prevLower = false
		case char == '-' || char == '.' || char == ' ':
			normalized.WriteByte('_')
			prevLower = false
		default:
			normalized.WriteRune(char)
			prevLower = unicode.IsLower(char) || unicode.IsDigit(char)
		}
	}
	return normalized.String()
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

func redact(attr slog.Attr) slog.Attr {
	if IsSensitiveKey(attr.Key) {
		return slog.String(attr.Key, Redacted)
	}
	value := attr.Value.Resolve()
	switch value.Kind() {
	case slog.KindGroup:
		group := value.Group()
		red := make([]slog.Attr, len(group))
		for i, g := range group {
			red[i] = redact(g)
		}
		return slog.Attr{Key: attr.Key, Value: slog.GroupValue(red...)}
	case slog.KindAny:
		return slog.Attr{Key: attr.Key, Value: redactAny(value.Any())}
	default:
		return slog.Attr{Key: attr.Key, Value: value}
	}
}

// redactAny makes an arbitrary value safe to log:
//
//   - proto messages are replaced by their type name, because requests carry
//     message content, recipients and credentials;
//   - http.Header values of sensitive headers (Authorization, Cookie,
//     X-Api-Key, …) are redacted;
//   - errors keep their message, as the JSON handler prints them;
//   - structs, maps, slices and pointers are converted to their JSON form and
//     every sensitive key inside is redacted, at any depth;
//   - other values (numbers, strings, byte slices, …) are kept.
func redactAny(raw any) slog.Value {
	switch typed := raw.(type) {
	case nil:
		return slog.AnyValue(nil)
	case proto.Message:
		return slog.StringValue(Redacted + " " + string(proto.MessageName(typed)))
	case http.Header:
		return slog.AnyValue(redactHeader(typed))
	case *http.Header:
		if typed == nil {
			return slog.AnyValue(nil)
		}
		return slog.AnyValue(redactHeader(*typed))
	}
	if _, custom := raw.(json.Marshaler); !custom {
		if err, ok := raw.(error); ok {
			return slog.AnyValue(err)
		}
	}
	switch reflect.TypeOf(raw).Kind() {
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array, reflect.Pointer, reflect.Interface:
		if b, ok := raw.([]byte); ok {
			return slog.AnyValue(b)
		}
		return redactJSON(raw)
	default:
		return slog.AnyValue(raw)
	}
}

// redactHeader returns a copy of h with the values of sensitive headers
// replaced.
func redactHeader(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for name, values := range h {
		if IsSensitiveKey(name) {
			out[name] = []string{Redacted}
			continue
		}
		out[name] = slices.Clone(values)
	}
	return out
}

// redactJSON converts x to its JSON form, which is what the JSON handler would
// print, and redacts sensitive object keys at any depth. A value that cannot
// be encoded is replaced by its type name.
func redactJSON(x any) slog.Value {
	raw, err := json.Marshal(x)
	if err != nil {
		return slog.StringValue(fmt.Sprintf("%s unloggable %T", Redacted, x))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep int64 precision
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return slog.StringValue(fmt.Sprintf("%s unloggable %T", Redacted, x))
	}
	return slog.AnyValue(redactGeneric(generic))
}

// redactGeneric redacts sensitive keys in a decoded JSON value.
func redactGeneric(raw any) any {
	switch typed := raw.(type) {
	case map[string]any:
		for k, val := range typed {
			if IsSensitiveKey(k) {
				typed[k] = Redacted
				continue
			}
			typed[k] = redactGeneric(val)
		}
		return typed
	case []any:
		for i := range typed {
			typed[i] = redactGeneric(typed[i])
		}
		return typed
	default:
		return raw
	}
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

// Line returns s with carriage returns and line feeds removed, for a log
// attribute that holds outside input (a header, an envelope address, a
// scanner reply). The JSON handler of New already escapes them; Line keeps
// the value on one line under any handler and marks the value as checked
// for code scanning.
func Line(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), "\r", "")
}
