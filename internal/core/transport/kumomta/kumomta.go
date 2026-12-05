// Package kumomta is the KumoMTA driver of transport.Transport
// (CONCORD_TRANSPORT_DRIVER=kumomta): it injects each recipient's copy of a
// DKIM-signed message through KumoMTA's HTTP injection API
// (POST /api/inject/v1) and reports a result per recipient (ADR-002,
// docs/DELIVERABILITY.md §4).
//
// Every recipient gets its own envelope sender, a VERP address on the
// aligned return-path host bounce.<verified sending domain> whose local part is a
// signed verp.Token (organization, message, recipient position). KumoMTA's
// log hook reports Delivery, TransientFailure, Bounce, Expiration and
// Feedback records with that sender, and the core ties them back to the
// message from the token alone.
//
// The message is sent verbatim (template_dialect Static): the core has
// already signed it, so KumoMTA must not template or re-sign it. Three
// headers are prepended for KumoMTA's shaping policy, which moves them into
// message metadata and removes them before delivery (deploy/kumomta):
//
//	X-Concord-Tenant: <org id>      per-tenant shaping and log attribution
//	X-Concord-Pool:   <pool>        egress pool (probation, tx, mkt, dedicated)
//	X-Concord-Stream: <stream>      transactional or marketing
//
// The headers are not covered by the DKIM signature, so adding and removing
// them does not break it.
package kumomta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/core/verp"
)

// Name is the driver name.
const Name = "kumomta"

// InjectPath is KumoMTA's HTTP injection endpoint.
const InjectPath = "/api/inject/v1"

// Pools (docs/DELIVERABILITY.md §4.1). KumoMTA maps "dedicated" to the
// tenant's own pool from X-Concord-Tenant.
const (
	PoolProbation = "probation"
	PoolTx        = "tx"
	PoolMkt       = "mkt"
	PoolDedicated = "dedicated"
)

// Defaults.
const (
	DefaultTimeout     = 30 * time.Second
	DefaultMaxAttempts = 3
	DefaultConcurrency = 8
	maxResponseBytes   = 1 << 20
)

// ErrUnreachable wraps failures after which KumoMTA may not have the
// message (connection, timeout, 5xx, authentication); it matches
// model.ErrUnavailable so the caller retries later.
var ErrUnreachable = fmt.Errorf("kumomta unreachable: %w", model.ErrUnavailable)

// Config configures the injector.
type Config struct {
	// URL is KumoMTA's HTTP listener base URL (CONCORD_KUMOMTA_URL), for
	// example https://kumomta:8000.
	URL string
	// Token, when set, is sent as "Authorization: Bearer"
	// (CONCORD_KUMOMTA_TOKEN). Never logged.
	Token string
	// Username and Password, when Username is set, use HTTP basic auth
	// instead (CONCORD_KUMOMTA_USERNAME, CONCORD_KUMOMTA_PASSWORD).
	Username string
	// Password is the basic-auth password. Never logged.
	Password string
	// AllowInsecure permits credentials over plain http:// (development
	// only).
	AllowInsecure bool
	// Codec signs the VERP return paths; required.
	Codec *verp.Codec
	// Timeout bounds one HTTP attempt; 0 uses DefaultTimeout.
	Timeout time.Duration
	// MaxAttempts bounds the attempts of one injection. Only failures that
	// prove KumoMTA did not take the message are retried (connection
	// refused, 429, 503). 0 uses DefaultMaxAttempts.
	MaxAttempts int
	// Backoff is the wait before retry attempt n (n >= 2); nil waits
	// 200ms*(n-1).
	Backoff func(attempt int) time.Duration
	// Concurrency bounds parallel injections of one message's recipients;
	// 0 uses DefaultConcurrency.
	Concurrency int
	// Client overrides the HTTP client (tests); nil uses a client without
	// redirects.
	Client *http.Client
}

// Injector is a transport.Transport over KumoMTA's HTTP API. It is safe for
// concurrent use.
type Injector struct {
	cfg      Config
	endpoint string
	client   *http.Client
}

var _ transport.Transport = (*Injector)(nil)

// New validates cfg and returns the injector. Errors: model.ErrInvalid.
func New(cfg Config) (*Injector, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, model.Invalid("kumomta_url", "must be an absolute http(s) URL")
	}
	if cfg.Codec == nil {
		return nil, model.Invalid("verp_secrets", "a VERP codec is required")
	}
	if cfg.Token != "" && cfg.Username != "" {
		return nil, model.Invalid("kumomta_token", "set a bearer token or basic auth, not both")
	}
	if u.Scheme == "http" && (cfg.Token != "" || cfg.Username != "") && !cfg.AllowInsecure {
		return nil, model.Invalid("kumomta_url", "credentials require https")
	}
	cfg = cfg.withDefaults()
	client := cfg.Client
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &Injector{cfg: cfg, endpoint: strings.TrimSuffix(u.String(), "/") + InjectPath, client: client}, nil
}

func (cfg Config) withDefaults() Config {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = DefaultConcurrency
	}
	if cfg.Backoff == nil {
		cfg.Backoff = func(n int) time.Duration { return time.Duration(n-1) * 200 * time.Millisecond }
	}
	return cfg
}

// PoolFor selects the egress pool of a message. Only verified and
// enterprise organizations reach the shared or dedicated pools; every other
// tier (probation, suspended, empty or unknown) falls back to probation,
// never to a better reputation.
func PoolFor(tier model.TrustTier, stream model.Stream) string {
	switch {
	case tier == model.TrustEnterpriseDedicated:
		return PoolDedicated
	case tier != model.TrustVerified:
		return PoolProbation
	case stream == model.StreamMarketing:
		return PoolMkt
	default:
		return PoolTx
	}
}

// injectRequest is the body of POST /api/inject/v1.
type injectRequest struct {
	EnvelopeSender  string       `json:"envelope_sender"`
	Content         string       `json:"content"`
	Recipients      []injectRcpt `json:"recipients"`
	TemplateDialect string       `json:"template_dialect"`
}

type injectRcpt struct {
	Email string `json:"email"`
}

// injectResponse is KumoMTA's InjectV1Response.
type injectResponse struct {
	SuccessCount int      `json:"success_count"`
	FailCount    int      `json:"fail_count"`
	Errors       []string `json:"errors"`
}

// Send implements transport.Transport. Each recipient is injected
// separately (its own VERP sender). An error means no recipient was
// accepted and every attempt failed with ErrUnreachable; otherwise the
// unreachable recipients are reported deferred.
func (k *Injector) Send(ctx context.Context, env transport.Envelope, msg []byte) ([]transport.Result, error) {
	if len(env.To) == 0 {
		return nil, model.Invalid("to", "at least one recipient is required")
	}
	if len(env.Positions) != len(env.To) || env.OrgID == "" || env.MessageID == "" {
		return nil, model.Invalid("envelope", "the message identity and recipient positions are required")
	}
	domain := strings.ToLower(strings.TrimSuffix(env.Domain, "."))
	if domain == "" || strings.ContainsAny(domain, "@ ") {
		return nil, model.Invalid("domain", "the verified sending domain is required")
	}
	// The return-path host is the one customers CNAME: bounce.<verified
	// domain>, even when From is on a subdomain of it. Every address is
	// built before any injection starts, so a failure leaves nothing
	// running.
	senders := make([]string, len(env.To))
	for i := range env.To {
		sender, err := k.cfg.Codec.Address(verp.Token{
			OrgID: env.OrgID, MessageID: env.MessageID, Recipient: env.Positions[i],
		}, "bounce."+domain)
		if err != nil {
			return nil, fmt.Errorf("kumomta: return path: %w", err)
		}
		senders[i] = sender
	}
	content := k.withHeaders(env, msg)
	results := make([]transport.Result, len(env.To))
	errs := make([]error, len(env.To))
	sem := make(chan struct{}, k.cfg.Concurrency)
	var wg sync.WaitGroup
	for i := range env.To {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i], errs[i] = k.inject(ctx, senders[i], env.To[i], content)
		})
	}
	wg.Wait()
	unreachable := 0
	for i, err := range errs {
		if err != nil {
			unreachable++
			results[i] = transport.Result{
				Recipient: env.To[i], Outcome: transport.OutcomeDeferred,
				Detail: transport.SanitizeDetail(err.Error()),
			}
		}
	}
	if unreachable == len(env.To) {
		return nil, errs[0]
	}
	return results, nil
}

func (k *Injector) withHeaders(env transport.Envelope, msg []byte) string {
	var b strings.Builder
	b.Grow(len(msg) + 128)
	b.WriteString("X-Concord-Tenant: " + string(env.OrgID) + "\r\n")
	b.WriteString("X-Concord-Pool: " + PoolFor(env.Tier, env.Stream) + "\r\n")
	if env.Stream.Valid() {
		b.WriteString("X-Concord-Stream: " + string(env.Stream) + "\r\n")
	}
	b.Write(msg)
	return b.String()
}

// inject injects one recipient, retrying only failures that prove the
// message was not taken.
func (k *Injector) inject(ctx context.Context, sender, rcpt, content string) (transport.Result, error) {
	body, err := json.Marshal(injectRequest{
		EnvelopeSender: sender, Content: content, Recipients: []injectRcpt{{Email: rcpt}}, TemplateDialect: "Static",
	})
	if err != nil {
		return transport.Result{}, fmt.Errorf("kumomta: encoding request: %w", err)
	}
	var lastErr error
	for attempt := 1; attempt <= k.cfg.MaxAttempts; attempt++ {
		if attempt > 1 {
			if err := sleep(ctx, k.cfg.Backoff(attempt)); err != nil {
				return transport.Result{}, fmt.Errorf("%w: %w", ErrUnreachable, err)
			}
		}
		res, retry, err := k.attempt(ctx, rcpt, body)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return transport.Result{}, lastErr
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err() //nolint:wrapcheck // the caller wraps it
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // the caller wraps it
	case <-t.C:
		return nil
	}
}

// attempt performs one POST. retry reports a failure that is safe to retry.
func (k *Injector) attempt(ctx context.Context, rcpt string, body []byte) (res transport.Result, retry bool, err error) {
	actx, cancel := context.WithTimeout(ctx, k.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(actx, http.MethodPost, k.endpoint, bytes.NewReader(body))
	if err != nil {
		return transport.Result{}, false, fmt.Errorf("kumomta: building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	switch {
	case k.cfg.Token != "":
		req.Header.Set("Authorization", "Bearer "+k.cfg.Token)
	case k.cfg.Username != "":
		req.SetBasicAuth(k.cfg.Username, k.cfg.Password)
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return transport.Result{}, refused(err), fmt.Errorf("%w: %s", ErrUnreachable, describe(err))
	}
	defer closeQuietly(resp.Body)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return transport.Result{}, false, fmt.Errorf("%w: reading response: %s", ErrUnreachable, describe(err))
	}
	return classifyResponse(rcpt, resp.StatusCode, raw)
}

func classifyResponse(rcpt string, status int, raw []byte) (transport.Result, bool, error) {
	switch {
	case status == http.StatusOK:
		var out injectResponse
		if err := json.Unmarshal(raw, &out); err != nil {
			return transport.Result{}, false, fmt.Errorf("%w: malformed response", ErrUnreachable)
		}
		if out.SuccessCount == 1 && out.FailCount == 0 {
			return transport.Result{Recipient: rcpt, Outcome: transport.OutcomeSent, Code: 250, Detail: "queued by kumomta"}, false, nil
		}
		return failedRecipient(rcpt, out.Errors), false, nil
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		return transport.Result{}, true, fmt.Errorf("%w: http %d", ErrUnreachable, status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return transport.Result{}, false, fmt.Errorf("%w: http %d: check the KumoMTA credentials", ErrUnreachable, status)
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		// A wrong URL (a proxy path prefix) or an incompatible KumoMTA: a
		// platform fault, never the recipient's, so the outbox retries.
		return transport.Result{}, false, fmt.Errorf("%w: http %d: check CONCORD_KUMOMTA_URL and the KumoMTA version", ErrUnreachable, status)
	case contentRefusal(status):
		// KumoMTA refused the message itself (malformed, too large):
		// retrying the same bytes cannot succeed.
		return transport.Result{
			Recipient: rcpt, Outcome: transport.OutcomeBounced, Code: 554, Enhanced: "5.3.0",
			Detail: "kumomta refused the injection (http " + strconv.Itoa(status) + ")",
		}, false, nil
	default:
		return transport.Result{}, false, fmt.Errorf("%w: http %d", ErrUnreachable, status)
	}
}

// contentRefusal reports the statuses with which KumoMTA's injection API
// refuses the message itself rather than the request's route or
// credentials. Every other status leaves the message to a retry.
func contentRefusal(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// failedRecipient maps a recipient KumoMTA did not queue. Its error is
// "<email>: <reason>"; a reason that starts with an SMTP reply ("550 5.7.1
// ...", from a policy rejection) is classified by that code, anything else is
// temporary.
func failedRecipient(rcpt string, errs []string) transport.Result {
	reason := "kumomta did not queue the recipient"
	if len(errs) > 0 {
		reason = errs[0]
		if p := rcpt + ": "; strings.HasPrefix(reason, p) {
			reason = reason[len(p):]
		}
	}
	res := transport.Result{Recipient: rcpt, Outcome: transport.OutcomeDeferred}
	fields := strings.Fields(reason)
	if len(fields) > 0 {
		if code, err := strconv.Atoi(fields[0]); err == nil && code >= 400 && code < 600 {
			res.Code = code
			res.Outcome = transport.OutcomeForCode(code)
			reason = strings.Join(fields[1:], " ")
			if len(fields) > 1 && strings.Count(fields[1], ".") == 2 && fields[1][0] == fields[0][0] {
				res.Enhanced = fields[1]
				reason = strings.Join(fields[2:], " ")
			}
		}
	}
	res.Detail = transport.SanitizeDetail(reason)
	return res
}

// closeQuietly closes a response body whose close error cannot change the
// outcome.
func closeQuietly(c io.Closer) {
	if err := c.Close(); err != nil {
		return
	}
}

// refused reports a failure before the request reached KumoMTA (the dial
// failed), which is always safe to retry.
func refused(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// describe returns a short cause without URLs or credentials.
func describe(err error) string {
	var op *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &op):
		return op.Op + " failed"
	default:
		return "request failed"
	}
}
