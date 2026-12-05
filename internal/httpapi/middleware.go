package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxRoute
)

// requestIDHeader is the correlation header on requests and responses.
const requestIDHeader = "X-Request-Id"

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func requestIDFrom(ctx context.Context) string {
	if id, ok := ctx.Value(ctxRequestID).(string); ok {
		return id
	}
	return ""
}

func newRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req_unavailable"
	}
	return "req_" + hex.EncodeToString(b[:])
}

// routeHolder lets the innermost handler tell the access log which route
// pattern matched, without the log middleware depending on the mux.
type routeHolder struct{ pattern string }

// statusWriter records the status code and body size.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += int64(n)
	return n, err //nolint:wrapcheck // transparent wrapper: the caller sees the writer's own error
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// requestID assigns the request ID, security headers and the route holder.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(requestIDHeader)
		if !requestIDPattern.MatchString(id) {
			id = newRequestID()
		}
		h := w.Header()
		h.Set(requestIDHeader, id)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		ctx := context.WithValue(r.Context(), ctxRequestID, id)
		ctx = context.WithValue(ctx, ctxRoute, &routeHolder{})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// accessLog logs one line per request: method, matched route pattern, status,
// size and duration. No path values, query, headers, addresses or bodies.
func accessLog(log *slog.Logger, now func() time.Time, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		route := ""
		if rh, ok := r.Context().Value(ctxRoute).(*routeHolder); ok {
			route = rh.pattern
		}
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		log.InfoContext(r.Context(), "http request",
			"method", r.Method,
			"route", route,
			"status", status,
			"bytes", sw.bytes,
			"duration_ms", now().Sub(start).Milliseconds(),
			"request_id", requestIDFrom(r.Context()),
		)
	})
}

// recoverer turns a handler panic into a 500 problem.
func recoverer(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler { //nolint:errorlint // sentinel panic value, not an error chain
				panic(rec)
			}
			// Only the panic's type is logged: its value may hold request data.
			log.ErrorContext(ctx, "handler panic", "panic_type", typeName(rec), "request_id", requestIDFrom(ctx))
			writeProblem(w, r, 0, reason.Internal, "", "", 0)
		}()
		next.ServeHTTP(w, r)
	})
}

func typeName(v any) string {
	if e, ok := v.(error); ok {
		var re interface{ RuntimeError() }
		if errors.As(e, &re) {
			return "runtime error"
		}
		return "error"
	}
	return "value"
}

// rateLimit enforces the per-credential token bucket and emits RateLimit-*.
// The bucket key is the key prefix (kind and key ID, never the secret); a
// request without a parseable key is bucketed by remote address.
func rateLimit(l *limiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := l.allow(limiterKey(r))
		h := w.Header()
		h.Set("RateLimit-Limit", strconv.Itoa(d.limit))
		h.Set("RateLimit-Remaining", strconv.Itoa(d.remaining))
		h.Set("RateLimit-Reset", strconv.Itoa(d.resetSecs))
		if !d.allowed {
			writeProblem(w, r, 0, reason.RateLimited, "Too many requests for this key; slow down.", "", d.retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func limiterKey(r *http.Request) string {
	if tok, err := authn.BearerToken(r.Header); err == nil {
		// Only the non-secret prefix is inspected; the core validates the key.
		if parts := strings.SplitN(tok, "_", 4); len(parts) == 4 {
			if kind, id, perr := authn.ParsePrefix(strings.Join(parts[:3], "_")); perr == nil {
				return "key:" + authn.Prefix(kind, id)
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return "ip:" + host
}

// bodyLimit caps the request body.
func bodyLimit(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}
