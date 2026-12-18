package staffapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
	"github.com/meghrazchi/concord/internal/staff"
)

// Paths and headers of the staff API.
const (
	// Prefix is the path prefix of every staff API route.
	Prefix = "/admin/v1"
	// CSRFHeader carries the session's CSRF token on unsafe requests.
	CSRFHeader = "X-Concord-CSRF"
	// maxBodyBytes bounds a request body.
	maxBodyBytes = 64 << 10
	// coreCallTimeout bounds the Mail Core calls of one request.
	coreCallTimeout = 30 * time.Second
)

// Options configures New.
type Options struct {
	// Admin performs the operations.
	Admin *staff.Admin
	// Identity verifies the Zero Trust assertion.
	Identity *staff.Identity
	// Roster resolves a session's staff ID to the member's current role.
	Roster *staff.Roster
	// Sessions signs and verifies session cookies.
	Sessions *staff.SessionCodec
	// Origin is the staff console's origin (scheme://host[:port]): the only
	// Origin an unsafe request may carry. An https origin makes the cookie
	// Secure.
	Origin string
	// Logger receives one access line per request (no body, no query).
	Logger *slog.Logger
	// Meter records concord_staff_requests_total and
	// concord_staff_request_duration_seconds; nil records nothing.
	Meter metric.Meter
}

// Handler is the staff console backend.
type Handler struct {
	opts     Options
	mux      *http.ServeMux
	secure   bool
	requests metric.Int64Counter
	duration metric.Float64Histogram
	routes   []Route
}

// ErrOptions reports unusable Options.
var ErrOptions = errors.New("staffapi: invalid options")

// New validates opts and returns the handler.
func New(opts Options) (*Handler, error) {
	origin, err := url.Parse(opts.Origin)
	switch {
	case opts.Admin == nil || opts.Identity == nil || opts.Roster == nil || opts.Sessions == nil:
		return nil, errors.Join(ErrOptions, errors.New("admin, identity, roster and sessions are required"))
	case err != nil || origin.Host == "" || origin.Path != "" || (origin.Scheme != "https" && origin.Scheme != "http"):
		return nil, errors.Join(ErrOptions, errors.New("origin must be an origin such as https://staff.example.com"))
	}
	if opts.Logger == nil {
		opts.Logger = logging.Discard()
	}
	if opts.Meter == nil {
		opts.Meter = noop.NewMeterProvider().Meter("staffapi")
	}
	handler := &Handler{opts: opts, mux: http.NewServeMux(), secure: origin.Scheme == "https"}
	if handler.requests, err = opts.Meter.Int64Counter("concord_staff_requests_total",
		metric.WithDescription("Staff console requests by operation and result.")); err != nil {
		handler.requests = noop.Int64Counter{}
	}
	if handler.duration, err = opts.Meter.Float64Histogram("concord_staff_request_duration_seconds",
		metric.WithDescription("Staff console request duration by operation."), metric.WithUnit("s")); err != nil {
		handler.duration = noop.Float64Histogram{}
	}
	handler.routes = handler.buildRoutes()
	for i := range handler.routes {
		route := handler.routes[i]
		handler.mux.Handle(route.Method+" "+Prefix+route.Path, handler.guard(route))
	}
	return handler, nil
}

// ServeHTTP implements http.Handler. Unknown paths are a uniform 404.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get(requestIDHeader)
	if !requestIDPattern.MatchString(requestID) {
		requestID = newRequestID()
	}
	r.Header.Set(requestIDHeader, requestID)
	header := w.Header()
	header.Set(requestIDHeader, requestID)
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.mux.ServeHTTP(w, r)
}

// Route is one operation of the API.
type Route struct {
	// Name is the operation name used as the metric label and in tests.
	Name string
	// Method and Path are the HTTP method and the path below Prefix.
	Method, Path string
	// Write is true for a state change (CSRF-protected, audited).
	Write bool
	// Permission is what the operation needs; empty for the session
	// endpoints, which any rostered staff member may use.
	Permission staff.Permission
	// Backing is the Mail Core RPC behind it, for documentation and the
	// parity test; empty for the session endpoints.
	Backing string

	// anonymousSession marks POST /session: identity but no session yet.
	anonymousSession bool
	run              func(w http.ResponseWriter, r *http.Request, caller *requestCall) (status string)
}

// Routes lists the operations, sorted by name.
func (h *Handler) Routes() []Route {
	routes := slices.Clone(h.routes)
	slices.SortFunc(routes, func(a, b Route) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		default:
			return 0
		}
	})
	return routes
}

// requestCall is the authenticated context of one request.
type requestCall struct {
	actor     staff.Actor
	session   staff.Session
	requestID string
}

// guard authenticates the request, enforces the session and CSRF rules, runs
// the operation and records the metric and the access line.
func (h *Handler) guard(route Route) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		requestID := r.Header.Get(requestIDHeader)
		telemetry.SetHTTPRoute(r.Context(), Prefix+route.Path)
		caller, result := h.admit(w, r, route, requestID)
		if result == "" {
			ctx, cancel := context.WithTimeout(staff.WithRequestID(r.Context(), requestID), coreCallTimeout)
			defer cancel()
			result = route.run(w, r.WithContext(ctx), caller)
		}
		elapsed := time.Since(start)
		h.requests.Add(r.Context(), 1, metric.WithAttributes(attribute.String("operation", route.Name), attribute.String("result", result)))
		h.duration.Record(r.Context(), elapsed.Seconds(), metric.WithAttributes(attribute.String("operation", route.Name)))
		h.opts.Logger.InfoContext(r.Context(), "staff request", "operation", route.Name, "result", result,
			"staff_id", logging.Line(caller.actor.ID), "duration_ms", elapsed.Milliseconds(), "request_id", logging.Line(requestID))
	})
}
