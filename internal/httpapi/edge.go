package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/metric"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

// Edge defaults.
const (
	// DefaultEdgeCoreTimeout bounds one core call of the edge: a one-click
	// POST must be answered quickly (RFC 8058 receivers do not wait long).
	DefaultEdgeCoreTimeout = 5 * time.Second
	// MaxEdgeBodyBytes caps an edge request body. The one-click body is
	// "List-Unsubscribe=One-Click" (26 bytes); multipart framing adds a
	// few hundred.
	MaxEdgeBodyBytes = 4 << 10
	// MaxUnsubscribeToken bounds the token path segment (the core's limit).
	MaxUnsubscribeToken = 256
	// mtaSTSCacheSeconds is the HTTP cache lifetime of a policy response;
	// senders cache the policy itself for its max_age.
	mtaSTSCacheSeconds = 300
)

// DefaultEdgeRateLimit is the per-client-address limit of the edge: a
// mail client posts one unsubscribe per message, and an MTA fetches a
// policy once per max_age.
var DefaultEdgeRateLimit = RateLimit{Rate: 2, Burst: 20}

// DefaultTrackingRateLimit is the per-client-address limit of the tracking
// hosts (links.<domain>): one client address may be a mail provider's image
// proxy or a corporate link scanner that fetches for thousands of
// recipients.
var DefaultTrackingRateLimit = RateLimit{Rate: 50, Burst: 500}

// Paths of the edge.
const (
	unsubscribePrefix = "/u/"
	confirmPrefix     = "/c/"
	mtaSTSPath        = "/.well-known/mta-sts.txt"
	mtaSTSLabel       = "mta-sts."
	oneClickKey       = "List-Unsubscribe"
	oneClickValue     = "One-Click"
)

// EdgeOptions configures NewEdge.
type EdgeOptions struct {
	// CoreURL is the base URL of the Mail Core (CONCORD_CORE_URL).
	CoreURL string
	// Token is the edge's service token (CONCORD_EDGE_TOKEN). Never logged.
	Token string
	// UnsubscribeHost is the host that serves /u/{token}: the host of
	// CONCORD_UNSUBSCRIBE_BASE_URL, for example unsub.concord.example.
	// Empty serves no unsubscribe endpoint.
	UnsubscribeHost string
	// HTTPClient talks to the core; nil uses a client with CoreTimeout.
	HTTPClient connect.HTTPClient
	// CoreTimeout bounds each core call; zero means DefaultEdgeCoreTimeout.
	CoreTimeout time.Duration
	// Logger receives access logs; nil discards them.
	Logger *slog.Logger
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// RateLimit is the per-client-address limit; zero uses
	// DefaultEdgeRateLimit.
	RateLimit RateLimit
	// TrackingRateLimit is the per-client-address limit of the tracking
	// hosts; zero uses DefaultTrackingRateLimit.
	TrackingRateLimit RateLimit
	// SharedLimiter, when set, holds the per-address counters for every
	// replica (Valkey, CONCORD_VALKEY_URL), so the limit is per client, not
	// per client and replica. When it fails the replica's own limiter
	// decides and concord_edge_ratelimit_fallback_total counts it. Nil
	// limits per replica only.
	SharedLimiter SharedLimiter
	// Meter records the edge's metrics; nil records nothing.
	Meter metric.Meter
	// TrustedProxies are the proxies in front of the edge
	// (CONCORD_TRUSTED_PROXIES), as for the API.
	TrustedProxies []netip.Prefix
}

// Edge is the public, unauthenticated handler of concord-api --role=edge:
// RFC 8058 one-click unsubscribe and the billing provider's webhook
// (POST /webhooks/stripe) on the unsubscribe host, click and open
// tracking on links.<domain> hosts, MTA-STS
// policies (RFC 8461) on mta-sts.<domain> hosts, and mail-client
// autoconfig and autodiscover on autoconfig.<domain> and
// autodiscover.<domain> hosts. Every other host and path
// is a uniform 404. It holds no tenant state and no secret but its own
// service token: the core verifies every token and selects every tenant.
type Edge struct {
	http.Handler
	core      corev1connect.EdgeServiceClient
	token     string
	unsubHost string
	timeout   time.Duration
	log       *slog.Logger
	unsub     *http.ServeMux
	mtasts    *http.ServeMux
	mailCfg   *http.ServeMux
	track     *http.ServeMux
}

// withDefaults fills the options that were left empty.
func (o EdgeOptions) withDefaults() EdgeOptions {
	if o.Logger == nil {
		o.Logger = logging.Discard()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.RateLimit.Rate <= 0 || o.RateLimit.Burst <= 0 {
		o.RateLimit = DefaultEdgeRateLimit
	}
	if o.TrackingRateLimit.Rate <= 0 || o.TrackingRateLimit.Burst <= 0 {
		o.TrackingRateLimit = DefaultTrackingRateLimit
	}
	if o.CoreTimeout <= 0 {
		o.CoreTimeout = DefaultEdgeCoreTimeout
	}
	return o
}

// NewEdge builds the edge handler. It never opens a connection: the core
// is dialed on the first request.
func NewEdge(opts EdgeOptions) (*Edge, error) {
	coreEndpoint, err := url.Parse(opts.CoreURL)
	if err != nil || (coreEndpoint.Scheme != "http" && coreEndpoint.Scheme != "https") || coreEndpoint.Host == "" {
		return nil, errors.New("httpapi: CoreURL must be an absolute http(s) URL")
	}
	if len(opts.Token) < 32 {
		return nil, errors.New("httpapi: the edge token must be at least 32 bytes")
	}
	opts = opts.withDefaults()
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: opts.CoreTimeout}
	}
	edge := &Edge{
		core:  corev1connect.NewEdgeServiceClient(hc, coreEndpoint.String()),
		token: opts.Token, unsubHost: normalizeHost(opts.UnsubscribeHost), timeout: opts.CoreTimeout, log: opts.Logger,
		unsub: http.NewServeMux(), mtasts: http.NewServeMux(), mailCfg: http.NewServeMux(), track: http.NewServeMux(),
	}
	edge.unsub.HandleFunc("GET "+unsubscribePrefix+"{token}", edge.confirmPage)
	edge.unsub.HandleFunc("POST "+unsubscribePrefix+"{token}", edge.oneClick)
	edge.unsub.HandleFunc("GET "+confirmPrefix+"{token}", edge.confirmContactPage)
	edge.unsub.HandleFunc("POST "+confirmPrefix+"{token}", edge.confirmContact)
	edge.unsub.HandleFunc("POST "+billingWebhookPath, edge.billingWebhook)
	edge.track.HandleFunc("GET "+clickPrefix+"{token}", edge.click)
	edge.track.HandleFunc("GET "+openPrefix+"{token}", edge.open)
	edge.mtasts.HandleFunc("GET "+mtaSTSPath, edge.policy)
	edge.mailCfg.HandleFunc("GET "+thunderbirdWellKnownPath, edge.thunderbirdConfig)
	edge.mailCfg.HandleFunc("GET "+thunderbirdLegacyPath, edge.thunderbirdConfig)
	edge.mailCfg.HandleFunc("POST "+autodiscoverXMLPath, edge.autodiscoverXML)
	edge.mailCfg.HandleFunc("POST "+autodiscoverXMLPathCaps, edge.autodiscoverXML)
	edge.mailCfg.HandleFunc("GET "+autodiscoverJSONPath, edge.autodiscoverJSON)

	var handler http.Handler = http.HandlerFunc(edge.route)
	handler = edgeBodyLimit(handler)
	limit, err := newEdgeLimiter("", opts.RateLimit, opts.Now, opts.SharedLimiter, opts.Meter)
	if err != nil {
		return nil, err
	}
	trackingLimit, err := newEdgeLimiter("tracking:", opts.TrackingRateLimit, opts.Now, opts.SharedLimiter, opts.Meter)
	if err != nil {
		return nil, err
	}
	webhookLimit, err := newEdgeLimiter("billing-webhook:", DefaultBillingWebhookRateLimit, opts.Now, opts.SharedLimiter, opts.Meter)
	if err != nil {
		return nil, err
	}
	handler = edgeRateLimit(limit, trackingLimit, webhookLimit, handler)
	handler = edgeRecoverer(opts.Logger, handler)
	handler = accessLog(opts.Logger, opts.Now, handler)
	handler = clientAddress(opts.TrustedProxies, handler)
	handler = edgeHeaders(handler)
	handler = requestID(handler)
	edge.Handler = handler
	return edge, nil
}

// normalizeHost lower-cases a Host value and drops its port and trailing
// dot.
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(h, ".")
}

// route selects the mux by host. Unknown hosts, paths and methods all get
// the same 404 (a 405 would confirm that a path exists on a host).
func (e *Edge) route(w http.ResponseWriter, r *http.Request) {
	host := normalizeHost(r.Host)
	var mux *http.ServeMux
	switch {
	case e.unsubHost != "" && host == e.unsubHost:
		mux = e.unsub
	case strings.HasPrefix(host, mtaSTSLabel) && validPolicyDomain(strings.TrimPrefix(host, mtaSTSLabel)):
		mux = e.mtasts
	case isMailClientHost(host):
		mux = e.mailCfg
	case isTrackingHost(host):
		mux = e.track
	default:
		edgeNotFound(w)
		return
	}
	_, pattern := mux.Handler(r)
	if pattern == "" {
		edgeNotFound(w)
		return
	}
	setRoute(r, pattern)
	mux.ServeHTTP(w, r)
}

// isTrackingHost reports whether host is links.<domain>.
func isTrackingHost(host string) bool {
	domain, ok := strings.CutPrefix(normalizeHost(host), trackingHostLabel)
	return ok && validPolicyDomain(domain)
}

// isMailClientHost reports whether host is autoconfig.<domain> or
// autodiscover.<domain>.
func isMailClientHost(host string) bool {
	_, ok := mailClientHostDomain(host)
	return ok
}

// validPolicyDomain is a cheap syntax check of the domain below an mta-sts
// host before the core is asked: 1-253 characters, at least two labels of
// letters, digits and hyphens.
func validPolicyDomain(d string) bool {
	if d == "" || len(d) > 253 || !strings.Contains(d, ".") {
		return false
	}
	for label := range strings.SplitSeq(d, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// validTokenSyntax accepts the base64url alphabet only, so nothing else
// reaches the core or the page.
func validTokenSyntax(tok string, limit int) bool {
	if tok == "" || len(tok) > limit {
		return false
	}
	for i := range len(tok) {
		c := tok[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// coreCall performs one EdgeService call with the edge token, the request
// ID and the edge's timeout.
func edgeCall[Req, Resp any](e *Edge, r *http.Request, msg *Req,
	rpc func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error),
) (*Resp, error) {
	ctx, cancel := context.WithTimeout(r.Context(), e.timeout)
	defer cancel()
	req := connect.NewRequest(msg)
	req.Header().Set(authn.AuthorizationHeader, "Bearer "+e.token)
	req.Header().Set(requestIDHeader, requestIDFrom(r.Context()))
	res, err := rpc(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// edgeFailure answers a failed core call: 404 for NOT_FOUND (an invalid
// token or unknown domain, indistinguishable from each other), 503 with
// Retry-After for anything else, so the sender's mail client retries.
func (e *Edge) edgeFailure(w http.ResponseWriter, r *http.Request, err error) {
	if connect.CodeOf(err) == connect.CodeNotFound {
		edgeNotFound(w)
		return
	}
	e.log.WarnContext(r.Context(), "edge core call failed", "code", connect.CodeOf(err).String(),
		"request_id", requestIDFrom(r.Context()))
	w.Header().Set("Retry-After", strconv.Itoa(defaultRetryAfter503))
	edgeText(w, http.StatusServiceUnavailable, "Service temporarily unavailable; try again shortly.\n")
}

// confirmPage serves GET /u/{token}: a confirmation page with a button
// that posts the one-click body. It never unsubscribes: link scanners and
// previews fetch every URL of a message.
func (e *Edge) confirmPage(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	if !validTokenSyntax(tok, MaxUnsubscribeToken) {
		edgeNotFound(w)
		return
	}
	if _, err := edgeCall(e, r, &corev1.CheckUnsubscribeTokenRequest{Token: tok}, e.core.CheckUnsubscribeToken); err != nil {
		e.edgeFailure(w, r, err)
		return
	}
	edgeHTML(w, http.StatusOK, pageData{
		Title: "Unsubscribe", Message: "Do you want to stop receiving these emails?",
		Action: unsubscribePrefix + tok, Button: "Unsubscribe",
	})
}

// oneClick serves POST /u/{token} (RFC 8058 §3.2): the body must carry
// List-Unsubscribe=One-Click (form-urlencoded or multipart). No cookie,
// session or CSRF token is needed: the unguessable token is the
// authorization. Repeating it is harmless.
func (e *Edge) oneClick(w http.ResponseWriter, r *http.Request) {
	if !oneClickBody(r) {
		edgeText(w, http.StatusBadRequest, "The request body must be List-Unsubscribe=One-Click.\n")
		return
	}
	tok := r.PathValue("token")
	if !validTokenSyntax(tok, MaxUnsubscribeToken) {
		edgeNotFound(w)
		return
	}
	_, err := edgeCall(e, r, &corev1.UnsubscribeRequest{Token: tok, RequestId: requestIDFrom(r.Context())}, e.core.Unsubscribe)
	if err != nil {
		e.edgeFailure(w, r, err)
		return
	}
	edgeHTML(w, http.StatusOK, pageData{Title: "Unsubscribed", Message: "You have been unsubscribed. You will not receive these emails any more."})
}

// confirmContactPage serves GET /c/{token}: a page with a button that posts
// the confirmation. It never confirms: link scanners and previews fetch
// every URL of a message, and a scanner click must not subscribe anyone.
func (e *Edge) confirmContactPage(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	if !validTokenSyntax(tok, MaxUnsubscribeToken) {
		edgeNotFound(w)
		return
	}
	edgeHTML(w, http.StatusOK, pageData{
		Title: "Confirm your subscription", Message: "Do you want to receive these emails?",
		Action: confirmPrefix + tok, Button: "Confirm subscription",
	})
}

// confirmContact serves POST /c/{token}: the double opt-in of the contact
// the token names. Like the one-click unsubscribe it needs no cookie or
// CSRF token (the unguessable token is the authorization), and repeating it
// is harmless.
func (e *Edge) confirmContact(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	if !validTokenSyntax(tok, MaxUnsubscribeToken) {
		edgeNotFound(w)
		return
	}
	if _, err := edgeCall(e, r, &corev1.ConfirmContactRequest{Token: tok}, e.core.ConfirmContact); err != nil {
		if code := connect.CodeOf(err); code == connect.CodeAlreadyExists || code == connect.CodeFailedPrecondition {
			edgeHTML(w, http.StatusConflict, pageData{Title: "Cannot confirm", Message: "This address can no longer be subscribed through this link."})
			return
		}
		e.edgeFailure(w, r, err)
		return
	}
	edgeHTML(w, http.StatusOK, pageData{Title: "Subscription confirmed", Message: "Thank you. You will now receive these emails."})
}

// oneClickBody reports whether the POST body is the RFC 8058 one-click
// body. The body is bounded by bodyLimit.
func oneClickBody(r *http.Request) bool {
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	switch ct {
	case "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil {
			return false
		}
		return r.PostForm.Get(oneClickKey) == oneClickValue
	case "multipart/form-data":
		if err := r.ParseMultipartForm(MaxEdgeBodyBytes); err != nil {
			return false
		}
		defer func() {
			if err := r.MultipartForm.RemoveAll(); err != nil {
				return // only temporary files of a 4 KiB form; nothing to report
			}
		}()
		v := r.MultipartForm.Value[oneClickKey]
		return len(v) == 1 && v[0] == oneClickValue
	default:
		return false
	}
}

// policy serves GET https://mta-sts.<domain>/.well-known/mta-sts.txt.
func (e *Edge) policy(w http.ResponseWriter, r *http.Request) {
	domain := strings.TrimPrefix(normalizeHost(r.Host), mtaSTSLabel)
	res, err := edgeCall(e, r, &corev1.GetMTASTSPolicyRequest{Domain: domain}, e.core.GetMTASTSPolicy)
	if err != nil {
		e.edgeFailure(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "public, max-age="+strconv.Itoa(min(mtaSTSCacheSeconds, int(res.GetMaxAgeSeconds()))))
	edgeText(w, http.StatusOK, res.GetPolicy())
}

// edgeHeaders sets the security headers of every edge response; requestID
// (which wraps it) already set nosniff, no-referrer, no-store and a
// default-src 'none' CSP.
func edgeHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "interest-cohort=()")
		next.ServeHTTP(w, r)
	})
}

// edgeRecoverer turns a handler panic into a plain 500.
func edgeRecoverer(log *slog.Logger, next http.Handler) http.Handler {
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
			log.ErrorContext(ctx, "edge handler panic", "panic_type", typeName(rec), "request_id", requestIDFrom(ctx))
			edgeText(w, http.StatusInternalServerError, "Internal error.\n")
		}()
		next.ServeHTTP(w, r)
	})
}

// edgeNotFoundBody is the one body of every 404 of the edge.
const edgeNotFoundBody = "Not found.\n"

func edgeNotFound(w http.ResponseWriter) { edgeText(w, http.StatusNotFound, edgeNotFoundBody) }

func edgeText(w http.ResponseWriter, status int, body string) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	writeBody(w, []byte(body))
}

// pageData fills the edge page.
type pageData struct {
	Title, Message, Action, Button string
}

const pageStyle = "body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#1a1a1a}" +
	"button{font-size:1rem;padding:.6rem 1.2rem;cursor:pointer}"

// pageCSP allows only the page's own style (by hash) and form posts to
// the page's origin.
var pageCSP = func() string {
	sum := sha256.Sum256([]byte(pageStyle))
	return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
}()

var pageTemplate = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<title>{{.Title}}</title>
<style>` + pageStyle + `</style>
</head>
<body>
<h1>{{.Title}}</h1>
<p>{{.Message}}</p>
{{if .Action}}<form method="post" action="{{.Action}}">
<input type="hidden" name="List-Unsubscribe" value="One-Click">
<button type="submit">{{.Button}}</button>
</form>{{end}}
</body>
</html>
`))

func edgeHTML(w http.ResponseWriter, status int, d pageData) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", pageCSP)
	var b bytes.Buffer
	if err := pageTemplate.Execute(&b, d); err != nil {
		// Unreachable: the template and its fields are fixed strings.
		edgeText(w, http.StatusInternalServerError, "Internal error.\n")
		return
	}
	w.WriteHeader(status)
	writeBody(w, b.Bytes())
}
