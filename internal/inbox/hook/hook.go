// Package hook is the Stalwart MTA hook endpoint of concord-inbox
// (Stalwart "MTA Hooks": HTTP JSON, stages rcpt and data).
//
//   - RCPT: report addresses are accepted; any other recipient is
//     resolved through the Mail Core (cached briefly) and refused with
//     550 5.1.1 when it delivers nowhere, 451 4.3.0 when the core cannot
//     answer.
//   - DATA: the message is size-checked and virus-scanned (ClamAV, fail
//     closed), reports are forwarded to the core's FeedbackIngestService,
//     and recipients that match an inbound route are posted to the
//     route's webhook as email.inbound_parsed. Route and report recipients
//     are then removed from the delivery; the rest go to their mailboxes,
//     and each delivered message is queued for search indexing under its
//     mailbox (best effort: a failure to index never changes the verdict).
//
// Nothing logged by this package contains an address (only a digest
// prefix and the domain), a subject, a body, a URL or a secret.
package hook

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/inbox/reports"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clamav"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/search"
)

// Path is where the hook is served on the public listener.
const Path = "/v1/inbox/mta-hook"

// MinSecretBytes is the shortest accepted hook secret.
const MinSecretBytes = 32

// Virus actions.
const (
	VirusReject     = "reject"
	VirusQuarantine = "quarantine"
)

// Resolver is the part of the InboxSyncService client the hook uses.
type Resolver interface {
	ResolveRecipient(context.Context, *connect.Request[corev1.ResolveRecipientRequest]) (*connect.Response[corev1.ResolveRecipientResponse], error)
}

// Scanner scans a message for malware.
type Scanner interface {
	Scan(ctx context.Context, r io.Reader) (clamav.Verdict, error)
}

// Poster delivers a signed event to a route's webhook.
type Poster interface {
	Post(ctx context.Context, rawURL string, secret []byte, eventID string, body []byte) error
}

// MailIndexer receives the messages delivered to mailboxes for search
// indexing. Enqueue must never block or fail: indexing is best effort and
// never holds up delivery (internal/inbox/searchindex).
type MailIndexer interface {
	Enqueue(ctx context.Context, document search.Document)
}

// Options configures a Handler.
type Options struct {
	// Resolver resolves recipients (required).
	Resolver Resolver
	// Ingester forwards reports (required).
	Ingester reports.Ingester
	// Scanner scans messages (required).
	Scanner Scanner
	// Poster posts route events (required).
	Poster Poster
	// Attachments stores route attachments (default attach.None).
	Attachments attach.Store
	// Indexer receives the messages delivered to mailboxes for search
	// (optional: without it nothing is indexed).
	Indexer MailIndexer
	// Secret and PreviousSecret authenticate Stalwart (Bearer, or Basic
	// with the secret as password). Secret is required; both at least
	// MinSecretBytes.
	Secret, PreviousSecret string
	// ReportAddresses recognizes the report addresses.
	ReportAddresses reports.Addresses
	// MaxMessageBytes is the largest message accepted (default 25 MiB).
	MaxMessageBytes int64
	// VirusAction is VirusReject (default) or VirusQuarantine.
	VirusAction string
	// CacheTTL and CacheSize bound the RCPT resolution cache (defaults
	// 30s and 10000). Only the kind of a recipient is cached, never a
	// route's URL or secret.
	CacheTTL  time.Duration
	CacheSize int
	// CoreTimeout bounds one core call (default 5s).
	CoreTimeout time.Duration
	// Limits bound MIME parsing (default mimeparse.DefaultLimits).
	Limits mimeparse.Limits
	// Clock is the time source (default the wall clock).
	Clock clock.Clock
	// Logger receives verdict summaries (default discards).
	Logger *slog.Logger
	// Meter records metrics (nil records nothing).
	Meter metric.Meter
}

// Handler serves the MTA hook.
type Handler struct {
	o       Options
	secrets [][sha256.Size]byte
	cache   *cache
	m       metrics
}

// New validates o and returns a Handler.
func New(opts Options) (*Handler, error) {
	if opts.Resolver == nil || opts.Ingester == nil || opts.Scanner == nil || opts.Poster == nil {
		return nil, errors.New("hook: Resolver, Ingester, Scanner and Poster are required")
	}
	if len(opts.Secret) < MinSecretBytes {
		return nil, fmt.Errorf("hook: the hook secret must be at least %d bytes", MinSecretBytes)
	}
	handler := &Handler{o: opts, secrets: [][sha256.Size]byte{sha256.Sum256([]byte(opts.Secret))}}
	if opts.PreviousSecret != "" {
		if len(opts.PreviousSecret) < MinSecretBytes {
			return nil, fmt.Errorf("hook: the previous hook secret must be at least %d bytes", MinSecretBytes)
		}
		handler.secrets = append(handler.secrets, sha256.Sum256([]byte(opts.PreviousSecret)))
	}
	switch handler.o.VirusAction {
	case "":
		handler.o.VirusAction = VirusReject
	case VirusReject, VirusQuarantine:
	default:
		return nil, fmt.Errorf("hook: unknown virus action %q", opts.VirusAction)
	}
	handler.o.defaults()
	meter := opts.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("hook")
	}
	var err error
	if handler.m, err = newMetrics(meter); err != nil {
		return nil, err
	}
	handler.cache = newCache(handler.o.CacheSize, handler.o.CacheTTL, handler.o.Clock)
	return handler, nil
}

// defaults fills the optional fields of o.
func (o *Options) defaults() {
	if o.Attachments == nil {
		o.Attachments = attach.None{}
	}
	if o.MaxMessageBytes <= 0 {
		o.MaxMessageBytes = 25 << 20
	}
	if o.CacheTTL <= 0 {
		o.CacheTTL = 30 * time.Second
	}
	if o.CacheSize <= 0 {
		o.CacheSize = 10000
	}
	if o.CoreTimeout <= 0 {
		o.CoreTimeout = 5 * time.Second
	}
	if o.Limits == (mimeparse.Limits{}) {
		o.Limits = mimeparse.DefaultLimits
	}
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
}

// maxBody bounds a hook request: the message JSON-escaped plus envelope.
func (h *Handler) maxBody() int64 { return 2*h.o.MaxMessageBytes + 1<<20 }

// request is the subset of Stalwart's MTA hook request the hook reads.
// Unknown fields are ignored (Stalwart sends much more context).
type request struct {
	Context struct {
		Stage string `json:"stage"`
	} `json:"context"`
	Envelope struct {
		From struct {
			Address string `json:"address"`
		} `json:"from"`
		To []struct {
			Address string `json:"address"`
		} `json:"to"`
	} `json:"envelope"`
	Message *struct {
		// Headers are [name, raw value] pairs; the raw value keeps its
		// leading space and line ending.
		Headers  [][]string `json:"headers"`
		Contents string     `json:"contents"`
		Size     int64      `json:"size"`
	} `json:"message"`
}

// response is Stalwart's MTA hook response.
type response struct {
	Action        string         `json:"action"`
	Response      *smtpReply     `json:"response,omitempty"`
	Modifications []modification `json:"modifications,omitempty"`
}

type smtpReply struct {
	Status   int    `json:"status"`
	Enhanced string `json:"enhanced_status"`
	Message  string `json:"message"`
}

type modification struct {
	Type  string `json:"type"`
	Name  string `json:"name,omitempty"`
	Value string `json:"value"`
}

// verdict is a hook answer plus its metric reason.
type verdict struct {
	resp   response
	reason string
}

func accept(reason string, mods ...modification) verdict {
	return verdict{resp: response{Action: "accept", Modifications: mods}, reason: reason}
}

func reject(status int, enhanced, msg, reason string) verdict {
	return verdict{resp: response{Action: "reject", Response: &smtpReply{Status: status, Enhanced: enhanced, Message: msg}}, reason: reason}
}

func tempfail(reason string) verdict {
	return reject(451, "4.3.0", "Temporary failure, try again later", reason)
}

// kind is the metric verdict label of a response.
func (v verdict) kind() string {
	if v.resp.Action == "reject" && v.resp.Response != nil && v.resp.Response.Status < 500 {
		return "tempfail"
	}
	return v.resp.Action
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.authorized(r) {
		h.m.verdicts.Add(r.Context(), 1, metric.WithAttributes(attribute.String("stage", "none"),
			attribute.String("verdict", "refused"), attribute.String("reason", "unauthorized")))
		w.Header().Set("WWW-Authenticate", `Bearer realm="concord-inbox"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	var req request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, h.maxBody()))
	if err := dec.Decode(&req); err != nil || dec.More() {
		h.badRequest(w, r, "malformed")
		return
	}
	var decision verdict
	stage := req.Context.Stage
	switch stage {
	case "rcpt":
		if len(req.Envelope.To) == 0 {
			h.badRequest(w, r, "no_recipient")
			return
		}
		decision = h.rcpt(r.Context(), req.Envelope.To[len(req.Envelope.To)-1].Address)
	case "data":
		if req.Message == nil || len(req.Envelope.To) == 0 {
			h.badRequest(w, r, "no_message")
			return
		}
		decision = h.data(r.Context(), &req)
	default:
		stage, decision = "other", accept("other_stage")
	}
	h.m.verdicts.Add(r.Context(), 1, metric.WithAttributes(attribute.String("stage", stage),
		attribute.String("verdict", decision.kind()), attribute.String("reason", decision.reason)))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(decision.resp); err != nil {
		// Stalwart went away mid-answer; it treats that as a hook error.
		h.o.Logger.DebugContext(r.Context(), "inbox hook answer not written", "error", err)
	}
}

func (h *Handler) badRequest(w http.ResponseWriter, r *http.Request, reason string) {
	h.m.verdicts.Add(r.Context(), 1, metric.WithAttributes(attribute.String("stage", "none"),
		attribute.String("verdict", "refused"), attribute.String("reason", reason)))
	http.Error(w, "bad request", http.StatusBadRequest)
}

// authorized checks the Bearer token, or the Basic password, against the
// secrets in constant time.
func (h *Handler) authorized(r *http.Request) bool {
	token, err := authn.BearerToken(r.Header)
	if err != nil {
		_, pass, ok := r.BasicAuth()
		if !ok {
			return false
		}
		token = pass
	}
	got := sha256.Sum256([]byte(token))
	ok := 0
	for i := range h.secrets {
		ok |= subtle.ConstantTimeCompare(got[:], h.secrets[i][:])
	}
	return ok == 1
}

// rcpt decides one RCPT TO.
func (h *Handler) rcpt(ctx context.Context, addr string) verdict {
	if h.o.ReportAddresses.Kind(addr) != "" {
		return accept("report")
	}
	key := strings.ToLower(addr)
	k, ok := h.cache.get(key)
	if !ok {
		resp, err := h.resolve(ctx, addr)
		if err != nil {
			h.o.Logger.WarnContext(ctx, "inbox recipient resolution failed", "recipient", Redact(addr), "error_class", coreClass(err))
			return tempfail("resolve_error")
		}
		k = resp.GetKind()
		h.cache.put(key, k)
	}
	switch k {
	case corev1.RecipientKind_RECIPIENT_KIND_MAILBOX, corev1.RecipientKind_RECIPIENT_KIND_ALIAS:
		return accept("mailbox")
	case corev1.RecipientKind_RECIPIENT_KIND_ROUTE:
		return accept("route")
	default:
		return reject(550, "5.1.1", "Recipient address rejected: no such user", "unknown")
	}
}

func (h *Handler) resolve(ctx context.Context, addr string) (*corev1.ResolveRecipientResponse, error) {
	if len(addr) > 254 || !strings.Contains(addr, "@") {
		return &corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_UNKNOWN}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, h.o.CoreTimeout)
	defer cancel()
	resp, err := h.o.Resolver.ResolveRecipient(ctx, connect.NewRequest(&corev1.ResolveRecipientRequest{Address: addr}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeInvalidArgument {
			return &corev1.ResolveRecipientResponse{Kind: corev1.RecipientKind_RECIPIENT_KIND_UNKNOWN}, nil
		}
		return nil, fmt.Errorf("resolve recipient: %w", err)
	}
	return resp.Msg, nil
}

// coreClass is a closed label for a core error.
func coreClass(err error) string {
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated, connect.CodePermissionDenied:
		return "auth"
	case connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return "timeout"
	default:
		return "unavailable"
	}
}

// Redact renders an address for logs: a digest prefix of the local part
// and the domain. The envelope comes from the sender, so a domain that is
// not a plain hostname (letters, digits, dots and hyphens, at most 253
// bytes) is logged as a digest too: no sender-chosen bytes reach a log.
func Redact(addr string) string {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return digest(addr)
	}
	domain := strings.ToLower(addr[at+1:])
	if !plainHostname(domain) {
		return digest(addr[:at]) + "@" + digest(domain)
	}
	return digest(addr[:at]) + "@" + logging.Line(domain)
}

// digest is the first four bytes of the SHA-256 of s, lower-cased, in hex.
func digest(s string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(s)))
	return hex.EncodeToString(sum[:4])
}

// plainHostname reports whether s holds only lower-case letters, digits,
// dots and hyphens, and is 1 to 253 bytes long.
func plainHostname(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

// eventID derives a stable event ID, so a message retried after a
// temporary failure posts the same event ID again (receivers dedupe).
func eventID(routeID, recipient, messageID string, raw []byte) string {
	hasher := sha256.New()
	for _, part := range []string{routeID, strings.ToLower(recipient)} {
		hasher.Write([]byte(part))
		hasher.Write([]byte{0})
	}
	if messageID != "" {
		hasher.Write([]byte("mid:" + messageID))
	} else {
		sum := sha256.Sum256(raw)
		hasher.Write([]byte("raw:"))
		hasher.Write(sum[:])
	}
	return "evt_" + strings.TrimRight(base64.RawURLEncoding.EncodeToString(hasher.Sum(nil)[:18]), "=")
}
