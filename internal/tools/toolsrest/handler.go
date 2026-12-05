// Package toolsrest serves the tool registry as tool-calling REST
// (docs/MCP_AND_TOOLS.md §2), mountable by concord-api and concord-mcp:
//
//	GET  /v1/tools?format=anthropic|openai|jsonschema
//	POST /v1/tools/{name}:invoke   {"input": {...}}
//
// GET returns the tools the caller's scopes allow, ready to pass to an LLM
// API. POST runs one call through tools.Invoker and answers 200 with
// {"content", "is_error", "reason"?, "fix"?, "retry_after"?}; tool failures
// are results, not HTTP errors. Transport failures (authentication, unknown
// tool, malformed body) are RFC 9457 problem documents. The package contains
// no tool logic.
package toolsrest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
)

// DefaultMaxBodyBytes bounds an invoke request body.
const DefaultMaxBodyBytes = 2 << 20

// PrincipalResolver authenticates bearer keys (tools.Authenticator).
type PrincipalResolver interface {
	// Authenticate resolves bearer; errors wrap tools.ErrUnauthenticated or
	// tools.ErrAuthUnavailable.
	Authenticate(ctx context.Context, bearer string) (tools.Principal, error)
}

// Config configures the handler.
type Config struct {
	// AllowedKinds limits the credential kinds accepted; empty allows every
	// kind the Mail Core authenticates (scopes still apply).
	AllowedKinds []authn.Kind
	// MaxBodyBytes bounds the invoke body (default 2 MiB).
	MaxBodyBytes int64
}

type handler struct {
	cfg  Config
	inv  *tools.Invoker
	auth PrincipalResolver
	log  *slog.Logger
	mux  *http.ServeMux
}

// NewHandler returns the /v1/tools handler. Mount it at "/v1/tools" and
// "/v1/tools/".
func NewHandler(inv *tools.Invoker, resolver PrincipalResolver, cfg Config, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	h := &handler{cfg: cfg, inv: inv, auth: resolver, log: log, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /v1/tools", h.list)
	h.mux.HandleFunc("POST /v1/tools/{call}", h.invoke)
	h.mux.HandleFunc("/v1/tools", h.methodNotAllowed("GET"))
	h.mux.HandleFunc("/v1/tools/{call}", h.methodNotAllowed("POST"))
	return h
}

// ServeHTTP sets the request ID and security headers, then routes.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := tools.RequestID(r.Header)
	r.Header.Set(tools.RequestIDHeader, id)
	w.Header().Set(tools.RequestIDHeader, id)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	h.mux.ServeHTTP(w, r)
}

func (h *handler) methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		writeProblem(w, r, http.StatusMethodNotAllowed, reason.InvalidArgument, "Use "+allow+" on this path.", "")
	}
}

// authenticate resolves the caller or writes the problem response.
func (h *handler) authenticate(w http.ResponseWriter, r *http.Request) (string, tools.Principal, bool) {
	bearer, err := authn.BearerToken(r.Header)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="concord"`)
		writeProblem(w, r, http.StatusUnauthorized, reason.Unauthenticated, "", "")
		return "", tools.Principal{}, false
	}
	p, err := h.auth.Authenticate(r.Context(), bearer)
	if err == nil && !tools.KindAllowed(p.Kind, h.cfg.AllowedKinds) {
		err = tools.ErrUnauthenticated
	}
	switch {
	case err == nil:
		return bearer, p, true
	case errors.Is(err, tools.ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", `Bearer realm="concord", error="invalid_token"`)
		writeProblem(w, r, http.StatusUnauthorized, reason.Unauthenticated, "", "")
	default:
		h.log.WarnContext(r.Context(), "authentication unavailable", "error", err)
		w.Header().Set("Retry-After", "1")
		writeProblem(w, r, http.StatusServiceUnavailable, reason.Unavailable, "", "")
	}
	return "", tools.Principal{}, false
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	format, err := tools.ParseFormat(r.URL.Query().Get("format"))
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, reason.InvalidArgument,
			"format must be anthropic, openai or jsonschema.", "format")
		return
	}
	_, p, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	body, err := tools.Export(format, h.inv.Registry().Visible(p))
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, reason.Internal, "", "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeBody(w, body)
}

type invokeRequest struct {
	Input json.RawMessage `json:"input"`
}

func (h *handler) invoke(w http.ResponseWriter, r *http.Request) {
	name, found := strings.CutSuffix(r.PathValue("call"), ":invoke")
	if !found || name == "" {
		writeProblem(w, r, http.StatusNotFound, reason.NotFound, "Call POST /v1/tools/{name}:invoke.", "")
		return
	}
	bearer, p, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if _, exists := h.inv.Registry().Lookup(name); !exists {
		writeProblem(w, r, http.StatusNotFound, reason.NotFound,
			"No tool with this name exists; list tools with GET /v1/tools.", "")
		return
	}
	in, status, detail := h.readBody(w, r)
	if status != 0 {
		r2 := reason.InvalidArgument
		if status == http.StatusRequestEntityTooLarge {
			r2 = reason.MessageTooLarge
		}
		writeProblem(w, r, status, r2, detail, "input")
		return
	}
	res := h.inv.Invoke(r.Context(), tools.Invocation{
		Tool:   name,
		Input:  in.Input,
		Call:   tools.Call{Bearer: bearer, Principal: p, RequestID: r.Header.Get(tools.RequestIDHeader)},
		Action: tools.ActionREST,
	})
	if res.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(res.RetryAfter))
	}
	writeJSON(w, http.StatusOK, res)
}

// readBody decodes {"input": {...}} strictly; status is non-zero on failure.
func (h *handler) readBody(w http.ResponseWriter, r *http.Request) (invokeRequest, int, string) {
	var in invokeRequest
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return in, http.StatusUnsupportedMediaType, "Send the body as application/json."
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.cfg.MaxBodyBytes))
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			return in, http.StatusRequestEntityTooLarge, "The request body is too large."
		}
		return in, http.StatusBadRequest, "The request body could not be read."
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.More() {
		return in, http.StatusBadRequest, `The body must be a JSON object {"input": {...}}.`
	}
	if t := bytes.TrimSpace(in.Input); len(t) > 0 && t[0] != '{' && !bytes.Equal(t, []byte("null")) {
		return in, http.StatusBadRequest, "input must be a JSON object."
	}
	if bytes.Equal(bytes.TrimSpace(in.Input), []byte("null")) {
		in.Input = nil
	}
	return in, 0, ""
}

// problem is an RFC 9457 problem document.
type problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail"`
	Field     string `json:"field,omitempty"`
	RequestID string `json:"request_id"`
}

func writeProblem(w http.ResponseWriter, r *http.Request, status int, rsn reason.Reason, detail, field string) {
	if detail == "" {
		detail = reason.MustInfo(rsn).Fix
	}
	p := problem{
		Type:      "https://docs.concord.example/errors/" + strings.ToLower(strings.ReplaceAll(string(rsn), "_", "-")),
		Title:     http.StatusText(status),
		Status:    status,
		Reason:    string(rsn),
		Detail:    detail,
		Field:     field,
		RequestID: r.Header.Get(tools.RequestIDHeader),
	}
	b, err := json.Marshal(p)
	if err != nil {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	writeBody(w, b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeBody(w, b)
}

// writeBody writes b; a failed write means the client went away, and the
// response cannot be changed any more.
func writeBody(w http.ResponseWriter, b []byte) {
	if _, err := w.Write(b); err != nil { //nolint:gosec // G705: JSON bodies with an explicit JSON content type and nosniff, never HTML
		return
	}
}
