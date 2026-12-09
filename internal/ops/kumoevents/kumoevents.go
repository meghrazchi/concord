// Package kumoevents is the concord-worker adapter that ingests KumoMTA's
// log-hook records (Delivery, TransientFailure, Bounce, Expiration,
// Feedback) and relays them to the Mail Core's
// DeliveryEventService.RecordDeliveryResults (docs/DELIVERABILITY.md §4.4,
// deploy/kumomta/init.lua).
//
// The endpoint is POST /kumomta/events. KumoMTA authenticates with a shared
// bearer secret (CONCORD_KUMO_HOOK_SECRET, and CONCORD_KUMO_HOOK_SECRET_PREVIOUS
// during a rotation), compared in constant time. The
// body is one JSON log record or an array of them, at most MaxBodyBytes.
// Records are translated, never trusted: the core attributes each one from
// its signed VERP return path, and redelivered records are harmless because
// the core is idempotent by the event key derived here from KumoMTA's
// message id, record type, attempt and time.
//
// Status codes tell KumoMTA's hook what to do: 200 recorded (or dropped as
// unattributable); 400, 413 and 415 permanent (the record can never be
// accepted, so KumoMTA drops it); anything else, including 401 and 503, is
// retried by KumoMTA for up to 3 days (deploy/kumomta/init.lua).
//
// The package holds no tenant state and calls the core only through the
// generated client; Mount adds it to any mux, so the worker can serve it
// beside its queue consumers.
package kumoevents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// Path is the ingestion endpoint.
const Path = "/kumomta/events"

// Limits.
const (
	// MaxBodyBytes bounds one request body.
	MaxBodyBytes = 4 << 20
	// MaxRecords bounds the records of one request.
	MaxRecords = 1000
	// batchSize is the records per core call (the RPC's limit).
	batchSize = 500
	// MinSecretBytes is the minimum length of the hook secret.
	MinSecretBytes = 32
	// DefaultCoreTimeout bounds the core calls of one request.
	DefaultCoreTimeout = 20 * time.Second
	// maxField bounds the string fields copied from a record.
	maxField = 1000
)

// Recorder is the core RPC the handler calls (the generated
// DeliveryEventService client satisfies it).
type Recorder interface {
	// RecordDeliveryResults records a batch.
	RecordDeliveryResults(ctx context.Context, req *connect.Request[corev1.RecordDeliveryResultsRequest]) (*connect.Response[corev1.RecordDeliveryResultsResponse], error)
}

// NewCoreClient returns a DeliveryEventService client at coreURL that
// authenticates with the worker token (CONCORD_WORKER_TOKEN).
func NewCoreClient(client connect.HTTPClient, coreURL, workerToken string) Recorder {
	return corev1connect.NewDeliveryEventServiceClient(client, strings.TrimSuffix(coreURL, "/"),
		connect.WithInterceptors(bearer(workerToken)))
}

// bearer sets the worker token on every outgoing call.
type bearer string

func (b bearer) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set(authn.AuthorizationHeader, "Bearer "+string(b))
		return next(ctx, req)
	}
}

func (b bearer) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (b bearer) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

// Config is the worker configuration of the endpoint (part of
// concord-worker's configuration).
type Config struct {
	// HookSecret is the bearer secret KumoMTA's log hook presents
	// (CONCORD_KUMO_HOOK_SECRET, at least 32 bytes); empty disables the
	// endpoint. Never logged.
	HookSecret string `env:"KUMO_HOOK_SECRET"`
	// HookSecretPrevious is also accepted during a rotation
	// (CONCORD_KUMO_HOOK_SECRET_PREVIOUS); empty when none. Never logged.
	HookSecretPrevious string `env:"KUMO_HOOK_SECRET_PREVIOUS"`
	// CoreURL is the Mail Core base URL. It is not read from the
	// environment here: the worker passes its own CONCORD_CORE_URL.
	CoreURL string
	// WorkerToken authenticates the worker to the core's service RPCs. It
	// is not read from the environment here: the worker passes its own
	// CONCORD_WORKER_TOKEN (the core's value). Never logged.
	WorkerToken string
}

// Enabled reports whether the endpoint is configured.
func (c *Config) Enabled() bool { return c.HookSecret != "" }

// Validate implements config.Validator: it checks the variables this
// package reads (the hook secrets). Setup also checks the core settings the
// worker passes in.
func (c *Config) Validate() error {
	if !c.Enabled() {
		return nil
	}
	var errs []error
	if len(c.HookSecret) < MinSecretBytes {
		errs = append(errs, config.Invalid("KUMO_HOOK_SECRET", "must be at least 32 bytes"))
	}
	if c.HookSecretPrevious != "" && len(c.HookSecretPrevious) < MinSecretBytes {
		errs = append(errs, config.Invalid("KUMO_HOOK_SECRET_PREVIOUS", "must be at least 32 bytes when set"))
	}
	return errors.Join(errs...)
}

// validateCore checks the core settings passed in by the worker.
func (c *Config) validateCore() error {
	var errs []error
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, config.Invalid("CORE_URL", "must be an absolute http(s) URL when CONCORD_KUMO_HOOK_SECRET is set"))
	}
	if len(c.WorkerToken) < MinSecretBytes {
		errs = append(errs, config.Invalid("WORKER_TOKEN", "must be at least 32 bytes when CONCORD_KUMO_HOOK_SECRET is set"))
	}
	return errors.Join(errs...)
}

// Setup returns the worker's public handler: the ingestion endpoint when
// configured, otherwise an empty mux (404 for everything).
func Setup(cfg Config, client connect.HTTPClient, log *slog.Logger) (http.Handler, error) {
	mux := http.NewServeMux()
	if !cfg.Enabled() {
		return mux, nil
	}
	if err := errors.Join(cfg.Validate(), cfg.validateCore()); err != nil {
		return nil, err
	}
	h, err := New(NewCoreClient(client, cfg.CoreURL, cfg.WorkerToken), Options{
		Secret: cfg.HookSecret, PreviousSecret: cfg.HookSecretPrevious, Logger: log,
	})
	if err != nil {
		return nil, err
	}
	h.Mount(mux)
	return mux, nil
}

// Options configure the handler.
type Options struct {
	// Secret is the bearer secret KumoMTA presents; at least MinSecretBytes.
	Secret string
	// PreviousSecret, when set, is accepted too, so the hook secret can be
	// rotated without refusing records; at least MinSecretBytes.
	PreviousSecret string
	// CoreTimeout bounds the core calls of one request; 0 uses
	// DefaultCoreTimeout.
	CoreTimeout time.Duration
	// Logger receives operational logs (never addresses); nil discards.
	Logger *slog.Logger
}

// Handler serves the ingestion endpoint.
type Handler struct {
	rec     Recorder
	secrets [][sha256.Size]byte
	timeout time.Duration
	log     *slog.Logger
}

// New returns the handler. Errors: a missing recorder or a short secret.
func New(rec Recorder, opts Options) (*Handler, error) {
	if rec == nil {
		return nil, errors.New("kumoevents: a recorder is required")
	}
	if len(opts.Secret) < MinSecretBytes {
		return nil, fmt.Errorf("kumoevents: the hook secret must be at least %d bytes", MinSecretBytes)
	}
	handler := &Handler{rec: rec, secrets: [][sha256.Size]byte{sha256.Sum256([]byte(opts.Secret))}, timeout: opts.CoreTimeout, log: opts.Logger}
	if opts.PreviousSecret != "" {
		if len(opts.PreviousSecret) < MinSecretBytes {
			return nil, fmt.Errorf("kumoevents: the previous hook secret must be at least %d bytes", MinSecretBytes)
		}
		handler.secrets = append(handler.secrets, sha256.Sum256([]byte(opts.PreviousSecret)))
	}
	if handler.timeout <= 0 {
		handler.timeout = DefaultCoreTimeout
	}
	if handler.log == nil {
		handler.log = slog.New(slog.DiscardHandler)
	}
	return handler, nil
}

// Mount registers the endpoint on mux.
func (h *Handler) Mount(mux *http.ServeMux) {
	mux.Handle("POST "+Path, h)
}

// record is the subset of KumoMTA's JsonLogRecord the core needs.
type record struct {
	Type           string          `json:"type"`
	ID             string          `json:"id"`
	Sender         string          `json:"sender"`
	Recipient      json.RawMessage `json:"recipient"`
	Response       response        `json:"response"`
	Timestamp      int64           `json:"timestamp"`
	EventTime      string          `json:"event_time"`
	NumAttempts    int             `json:"num_attempts"`
	FeedbackReport *feedback       `json:"feedback_report"`
}

type response struct {
	Code         int           `json:"code"`
	EnhancedCode *enhancedCode `json:"enhanced_code"`
	Content      string        `json:"content"`
}

type enhancedCode struct {
	Class   int `json:"class"`
	Subject int `json:"subject"`
	Detail  int `json:"detail"`
}

type feedback struct {
	FeedbackType     string   `json:"feedback_type"`
	OriginalMailFrom string   `json:"original_mail_from"`
	OriginalRcptTo   []string `json:"original_rcpto_to"`
}

var kinds = map[string]corev1.DeliveryResultKind{
	"Delivery":         corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_DELIVERED,
	"TransientFailure": corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_TRANSIENT_FAILURE,
	"Bounce":           corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_BOUNCE,
	"Expiration":       corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_EXPIRATION,
	"Feedback":         corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_FEEDBACK,
}

// summary is the JSON reply.
type summary struct {
	Recorded uint32 `json:"recorded"`
	Rejected uint32 `json:"rejected"`
	Ignored  uint32 `json:"ignored"`
}

func (h *Handler) authorized(r *http.Request) bool {
	token, err := authn.BearerToken(r.Header)
	if err != nil {
		return false
	}
	got := sha256.Sum256([]byte(token))
	ok := 0
	for i := range h.secrets {
		ok |= subtle.ConstantTimeCompare(got[:], h.secrets[i][:])
	}
	return ok == 1
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="concord-worker"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	records, err := decode(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	results, ignored := translate(records)
	sum := summary{Ignored: ignored}
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()
	for start := 0; start < len(results); start += batchSize {
		end := min(start+batchSize, len(results))
		resp, err := h.rec.RecordDeliveryResults(ctx, connect.NewRequest(&corev1.RecordDeliveryResultsRequest{Results: results[start:end]}))
		if err != nil {
			h.fail(ctx, w, err)
			return
		}
		sum.Recorded += resp.Msg.GetRecorded()
		sum.Rejected += resp.Msg.GetRejected()
		sum.Ignored += resp.Msg.GetIgnored()
	}
	if sum.Rejected > 0 {
		h.log.WarnContext(ctx, "kumomta records rejected by the core", "rejected", sum.Rejected)
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(sum); err != nil {
		h.log.DebugContext(ctx, "writing kumomta hook reply failed", "error", err)
	}
}

// fail maps a core error: an invalid batch is permanent (400), everything
// else is retried by KumoMTA (503).
func (h *Handler) fail(ctx context.Context, w http.ResponseWriter, err error) {
	code := connect.CodeOf(err)
	h.log.WarnContext(ctx, "relaying kumomta records to the core failed", "code", code.String())
	if code == connect.CodeInvalidArgument {
		http.Error(w, "the core refused the batch", http.StatusBadRequest)
		return
	}
	w.Header().Set("Retry-After", "30")
	http.Error(w, "the core is unavailable, retry later", http.StatusServiceUnavailable)
}

// decode parses one record or an array of records.
func decode(body []byte) ([]record, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, errors.New("empty body")
	}
	if body[0] != '[' {
		var one record
		if err := json.Unmarshal(body, &one); err != nil {
			return nil, errors.New("malformed log record")
		}
		return []record{one}, nil
	}
	var many []record
	if err := json.Unmarshal(body, &many); err != nil {
		return nil, errors.New("malformed log record array")
	}
	if len(many) > MaxRecords {
		return nil, fmt.Errorf("at most %d records per request", MaxRecords)
	}
	return many, nil
}

// translate maps records to core results; records of other types
// (Reception, AdminRebind, ...) are counted as ignored.
func translate(records []record) ([]*corev1.DeliveryResult, uint32) {
	out := make([]*corev1.DeliveryResult, 0, len(records))
	var ignored uint32
	for i := range records {
		record := &records[i]
		kind, ok := kinds[record.Type]
		if !ok {
			ignored++
			continue
		}
		res := &corev1.DeliveryResult{
			EventKey: eventKey(record), Kind: kind, ReturnPath: clip(record.Sender), Recipient: clip(firstRecipient(record.Recipient)),
			Diagnostic: clip(record.Response.Content), OccurTime: occurTime(record),
		}
		if c := record.Response.Code; c > 0 && c < 1000 {
			res.SmtpCode = uint32(c)
		}
		if e := record.Response.EnhancedCode; e != nil && e.Class > 0 {
			res.EnhancedStatus = strconv.Itoa(e.Class) + "." + strconv.Itoa(e.Subject) + "." + strconv.Itoa(e.Detail)
		}
		if record.Type == "Feedback" {
			// The record's own recipient is the FBL mailbox the report was
			// sent to, not the complainer. Only the report's
			// Original-Rcpt-To names the complainer; FBLs that redact it
			// leave the recipient to the VERP token.
			res.Recipient = ""
		}
		if fb := record.FeedbackReport; fb != nil {
			res.FeedbackType = clip(fb.FeedbackType)
			// The report concerns the original message: its envelope sender
			// is the VERP return path.
			if fb.OriginalMailFrom != "" {
				res.ReturnPath = clip(strings.Trim(fb.OriginalMailFrom, "<> "))
			}
			if len(fb.OriginalRcptTo) > 0 {
				res.Recipient = clip(fb.OriginalRcptTo[0])
			}
		}
		out = append(out, res)
	}
	return out, ignored
}

// eventKey identifies a record at its source: KumoMTA's spool id, record
// type, attempt, time and recipient.
func eventKey(r *record) string {
	h := sha256.New()
	for _, part := range []string{r.ID, r.Type, strconv.Itoa(r.NumAttempts), strconv.FormatInt(r.Timestamp, 10), r.EventTime, firstRecipient(r.Recipient)} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return "kumo:" + hex.EncodeToString(h.Sum(nil))
}

// firstRecipient reads the recipient field, a string or an array.
func firstRecipient(raw json.RawMessage) string {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		return many[0]
	}
	return ""
}

func occurTime(r *record) *timestamppb.Timestamp {
	if t, err := time.Parse(time.RFC3339Nano, r.EventTime); err == nil {
		return timestamppb.New(t)
	}
	if r.Timestamp > 0 {
		return timestamppb.New(time.Unix(r.Timestamp, 0))
	}
	return nil
}

// clip bounds a field and keeps it valid UTF-8 (proto strings must be).
func clip(s string) string {
	if len(s) > maxField {
		s = s[:maxField]
	}
	return strings.ToValidUTF8(s, "?")
}
