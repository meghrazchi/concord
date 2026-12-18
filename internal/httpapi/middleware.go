package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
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

// setRoute records the matched route pattern for the access log and for the
// HTTP server metrics and span (http.route): the mux sits below middleware
// that copies the request, so the instrumentation cannot read
// Request.Pattern itself.
func setRoute(r *http.Request, pattern string) {
	if rh, ok := r.Context().Value(ctxRoute).(*routeHolder); ok {
		rh.pattern = pattern
	}
	telemetry.SetHTTPRoute(r.Context(), pattern)
}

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
		r = r.WithContext(ctx)
		// Handlers that read the header (the tools mount) see the validated
		// ID, never the client's: WithContext shares the header map, so it
		// is cloned before the change.
		if r.Header.Get(requestIDHeader) != id {
			r.Header = r.Header.Clone()
			r.Header.Set(requestIDHeader, id)
		}
		next.ServeHTTP(w, r)
	})
}

// accessLog logs one line per request: method, matched route pattern, status,
// size and duration. No path values, query, headers, addresses or bodies.
func accessLog(log *slog.Logger, now func() time.Time, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := now()
		writer := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(writer, r)
		route := ""
		if rh, ok := r.Context().Value(ctxRoute).(*routeHolder); ok {
			route = rh.pattern
		}
		status := writer.status
		if status == 0 {
			status = http.StatusOK
		}
		log.InfoContext(r.Context(), "http request",
			"method", r.Method,
			"route", route,
			"status", status,
			"bytes", writer.bytes,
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

// ipBurstFactor scales the per-address limiter relative to the per-key one,
// so many credentials behind one NAT are not starved while key-ID rotation by
// an unauthenticated client is still bounded.
const ipBurstFactor = 10

// rateLimit enforces two token buckets and emits RateLimit-*. Every request
// is charged to a per-address bucket first, so rotating key IDs does not
// escape throttling. It is then charged to a per-credential bucket keyed by
// the non-secret prefix plus a short hash of the whole token, so a forged
// secret can never share (and drain) a real credential's bucket.
func rateLimit(cfg RateLimit, now func() time.Time, next http.Handler) http.Handler {
	perKey := newLimiter(cfg, now)
	perIP := newLimiter(RateLimit{Rate: cfg.Rate * ipBurstFactor, Burst: cfg.Burst * ipBurstFactor}, now)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ipDec := perIP.allow("ip:" + remoteHost(r))
		decision := ipDec
		if ipDec.allowed {
			if key, ok := credentialKey(r); ok {
				decision = perKey.allow(key)
			} else {
				decision = perKey.allow("ip:" + remoteHost(r))
			}
		}
		h := w.Header()
		h.Set("RateLimit-Limit", strconv.Itoa(decision.limit))
		h.Set("RateLimit-Remaining", strconv.Itoa(decision.remaining))
		h.Set("RateLimit-Reset", strconv.Itoa(decision.resetSecs))
		if !decision.allowed {
			writeProblem(w, r, 0, reason.RateLimited, "Too many requests; slow down.", "", decision.retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// credentialKey returns the bucket key for a well-formed bearer token. The
// secret is only hashed, never stored.
func credentialKey(r *http.Request) (string, bool) {
	if cred, ok := sessionCredentialFrom(r.Context()); ok {
		return sessionBucketKey(cred), true
	}
	tok, err := authn.BearerToken(r.Header)
	if err != nil {
		return "", false
	}
	parts := strings.SplitN(tok, "_", 4)
	if len(parts) != 4 {
		return "", false
	}
	kind, id, perr := authn.ParsePrefix(strings.Join(parts[:3], "_"))
	if perr != nil {
		return "", false
	}
	sum := sha256.Sum256([]byte(tok))
	return "key:" + authn.Prefix(kind, id) + ":" + hex.EncodeToString(sum[:8]), true
}

// bodyLimit caps the request body. A contact import carries a whole CSV
// file, so that one path has its own larger cap.
func bodyLimit(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			capBytes := limit
			if r.URL.Path == contactImportPath {
				capBytes = max(limit, MaxContactImportBytes)
			}
			r.Body = http.MaxBytesReader(w, r.Body, capBytes)
		}
		next.ServeHTTP(w, r)
	})
}
