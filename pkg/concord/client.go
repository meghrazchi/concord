// Package concord is the Go client for the Concord REST API.
//
//	c, err := concord.New(os.Getenv("CONCORD_API_KEY"))
//	res, err := c.Send(ctx, &concord.SendRequest{From: "hi@acme.com", To: []string{"you@example.com"}, Subject: "Hi", Text: "Hello"})
//	if errors.Is(err, concord.ErrSuppressed) { ... }
//
// Every POST carries an Idempotency-Key (generated unless supplied with
// IdempotencyKey), so the client retries 429, 503 and network failures safely
// with jittered exponential backoff that honors Retry-After. A POST made
// without a key is never retried. The API key is held in a redacting type and
// never appears in errors, logs or formatted output.
package concord

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the production API endpoint.
	DefaultBaseURL = "https://api.concord.example"
	// Version is the SDK version sent in the default User-Agent.
	Version = "0.1.0"

	defaultRetries    = 2
	defaultTimeout    = 30 * time.Second
	baseBackoff       = 500 * time.Millisecond
	maxBackoff        = 30 * time.Second
	maxRetryAfter     = 60 * time.Second
	maxResponseBytes  = 16 << 20
	maxProblemBytes   = 64 << 10
	maxRequestBytes   = 8 << 20
	idempotencyHeader = "Idempotency-Key"
)

// secret redacts itself in every formatting path.
type secret string

func (secret) String() string               { return "[REDACTED]" }
func (secret) GoString() string             { return "[REDACTED]" }
func (secret) LogValue() slog.Value         { return slog.StringValue("[REDACTED]") }
func (secret) MarshalText() ([]byte, error) { return []byte("[REDACTED]"), nil }
func (secret) Format(f fmt.State, _ rune)   { fmt.Fprint(f, "[REDACTED]") }
func (s secret) reveal() string             { return string(s) }

// Client talks to the Concord API. It is safe for concurrent use.
type Client struct {
	apiKey    *secret // pointer: fmt cannot reveal it when a Client is copied and printed
	baseURL   string
	http      *http.Client
	retries   int
	userAgent string
	autoKey   bool
	insecure  bool
	sleep     func(ctx context.Context, d time.Duration) error
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL sets the API origin, for example "https://api.acme.example". Plain
// http is accepted only for loopback hosts unless WithAllowInsecureHTTP is set.
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") } }

// WithHTTPClient sets the HTTP client; its Timeout and Transport are kept. Set a
// Timeout on the client or pass a context with a deadline on every call: a
// client with neither (such as http.DefaultClient) waits indefinitely.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithRetry sets the maximum number of retries after the first attempt
// (default 2). Zero or less disables retries.
func WithRetry(n int) Option { return func(c *Client) { c.retries = n } }

// WithUserAgent sets the User-Agent header.
func WithUserAgent(ua string) Option { return func(c *Client) { c.userAgent = ua } }

// WithAutoIdempotency toggles automatic Idempotency-Key generation for POSTs
// (default on). With it off, a POST without an explicit key is sent once and
// never retried.
func WithAutoIdempotency(on bool) Option { return func(c *Client) { c.autoKey = on } }

// WithAllowInsecureHTTP permits a non-loopback http:// base URL, which sends
// the API key in clear text. Use only inside a trusted network.
func WithAllowInsecureHTTP() Option { return func(c *Client) { c.insecure = true } }

// WithSleeper replaces the backoff sleep, mainly for tests. The function must
// return ctx.Err() if the context ends first.
func WithSleeper(f func(ctx context.Context, d time.Duration) error) Option {
	return func(c *Client) { c.sleep = f }
}

// CallOption modifies a single call.
type CallOption func(*callConfig)

type callConfig struct{ idemKey string }

// IdempotencyKey sets the Idempotency-Key for a POST instead of a generated
// one. Reuse the same key to retry the same logical operation across process
// restarts.
func IdempotencyKey(key string) CallOption { return func(cc *callConfig) { cc.idemKey = key } }

// New returns a Client for apiKey. It fails if the key is empty or the base
// URL is invalid or would send the key over clear-text http.
func New(apiKey string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("concord: empty API key")
	}
	client := &Client{
		apiKey:    ptr(secret(apiKey)),
		baseURL:   DefaultBaseURL,
		retries:   defaultRetries,
		userAgent: "concord-go/" + Version,
		autoKey:   true,
		sleep:     sleepCtx,
	}
	for _, o := range opts {
		o(client)
	}
	if client.http == nil {
		client.http = &http.Client{Timeout: defaultTimeout}
	}
	if client.retries < 0 {
		client.retries = 0
	}
	u, err := url.Parse(client.baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("concord: invalid base URL")
	}
	if u.Scheme == "http" && !client.insecure && !isLoopback(u.Hostname()) {
		return nil, errors.New("concord: refusing to send the API key over http; use https or WithAllowInsecureHTTP")
	}
	return client, nil
}

func ptr[T any](v T) *T { return &v }

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// String describes the client without the API key.
func (c *Client) String() string {
	return "concord.Client{baseURL: " + c.baseURL + ", apiKey: [REDACTED]}"
}

// GoString implements fmt.GoStringer without the API key.
func (c *Client) GoString() string { return c.String() }

// Format implements fmt.Formatter so no verb can print the API key.
func (c *Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("concord: wait interrupted: %w", ctx.Err())
	case <-t.C:
		return nil
	}
}

// newUUIDv4 returns a random RFC 4122 version 4 UUID.
func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("concord: generate idempotency key: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// backoff returns the jittered delay before retry number attempt (0-based).
func backoff(attempt int) time.Duration {
	d := baseBackoff << min(attempt, 10)
	if d > maxBackoff || d <= 0 {
		d = maxBackoff
	}
	half := int64(d / 2)
	n, err := rand.Int(rand.Reader, big.NewInt(half+1))
	if err != nil {
		return d
	}
	return time.Duration(half + n.Int64())
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(value); err == nil {
		if secs < 0 {
			return 0
		}
		// Saturate instead of overflowing: a delay this long is never
		// retried (see maxRetryAfter), and it must not wrap to negative.
		if int64(secs) > math.MaxInt64/int64(time.Second) {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// rawBody is a request body sent as it is, with its own content type (a CSV
// import file), instead of being encoded as JSON.
type rawBody struct {
	data        []byte
	contentType string
}

// prepare resolves call options, encodes the body and fixes the idempotency key.
func (c *Client) prepare(method string, in any, opts []CallOption) ([]byte, string, error) {
	var config callConfig
	for _, o := range opts {
		o(&config)
	}
	var payload []byte
	if raw, isRaw := in.(rawBody); isRaw {
		payload = raw.data
	} else if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return nil, "", fmt.Errorf("concord: encode request: %w", err)
		}
	}
	if in != nil {
		if len(payload) > maxRequestBytes {
			return nil, "", errors.New("concord: request body too large")
		}
	}
	if method == http.MethodPost && config.idemKey == "" && c.autoKey {
		k, err := newUUIDv4()
		if err != nil {
			return nil, "", err
		}
		config.idemKey = k
	}
	return payload, config.idemKey, nil
}

// do performs one logical API call with retries.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any, opts []CallOption) error {
	payload, idemKey, err := c.prepare(method, in, opts)
	if err != nil {
		return err
	}
	contentType := "application/json"
	if raw, isRaw := in.(rawBody); isRaw {
		contentType = raw.contentType
	}
	// A POST is replayable only when it carries an idempotency key.
	replayable := method != http.MethodPost || idemKey != ""

	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	for attempt := 0; ; attempt++ {
		status, header, err := c.once(ctx, method, target, payload, contentType, idemKey, out)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("concord: %w", ctx.Err())
		}
		wait, retry := c.shouldRetry(err, status, header, replayable, attempt)
		if !retry {
			return err
		}
		if serr := c.sleep(ctx, wait); serr != nil {
			return fmt.Errorf("concord: %w", serr)
		}
	}
}

func (c *Client) shouldRetry(err error, status int, header http.Header, replayable bool, attempt int) (time.Duration, bool) {
	if !replayable || attempt >= c.retries {
		return 0, false
	}
	var apiErr *Error
	if errors.As(err, &apiErr) {
		if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
			return 0, false
		}
		ra := parseRetryAfter(header.Get("Retry-After"), time.Now())
		if ra > maxRetryAfter {
			return 0, false
		}
		if ra > 0 {
			return ra, true
		}
		return backoff(attempt), true
	}
	var nerr *netError
	if errors.As(err, &nerr) {
		return backoff(attempt), true
	}
	return 0, false
}

// netError marks transport-level failures, which are retryable.
type netError struct{ err error }

func (e *netError) Error() string { return e.err.Error() }
func (e *netError) Unwrap() error { return e.err }

func (c *Client) once(ctx context.Context, method, target string, payload []byte, contentType, idemKey string, out any) (int, http.Header, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, nil, errors.New("concord: build request")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey.reveal())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if payload != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if idemKey != "" {
		req.Header.Set(idempotencyHeader, idemKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Drop *url.Error: its URL carries query strings that may hold addresses.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, nil, &netError{fmt.Errorf("concord: %s request failed: %w", method, err)}
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || resp.StatusCode == http.StatusNoContent {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes)) //nolint:errcheck,gosec // draining only to reuse the connection
			return resp.StatusCode, resp.Header, nil
		}
		if file, ok := out.(*fileResponse); ok {
			content, rerr := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes))
			if rerr != nil {
				return resp.StatusCode, resp.Header, &netError{fmt.Errorf("concord: read download: %w", rerr)}
			}
			file.content = content
			return resp.StatusCode, resp.Header, nil
		}
		dec := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes))
		if derr := dec.Decode(out); derr != nil {
			return resp.StatusCode, resp.Header, fmt.Errorf("concord: decode response: %w", derr)
		}
		return resp.StatusCode, resp.Header, nil
	}
	return resp.StatusCode, resp.Header, decodeProblem(resp)
}

type problem struct {
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail"`
	Field     string `json:"field"`
	RequestID string `json:"request_id"`
	// ContentRules is set on CONTENT_REJECTED.
	ContentRules []string `json:"content_rules"`
}

func decodeProblem(resp *http.Response) *Error {
	apiError := &Error{
		Status:     resp.StatusCode,
		RequestID:  resp.Header.Get("X-Request-Id"),
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxProblemBytes)) //nolint:errcheck,gosec // best effort: a short read just yields a less detailed error
	var p problem
	if json.Unmarshal(raw, &p) == nil {
		apiError.Reason, apiError.Title, apiError.Detail, apiError.Field, apiError.ContentRules = p.Reason, p.Title, p.Detail, p.Field, p.ContentRules
		if p.RequestID != "" {
			apiError.RequestID = p.RequestID
		}
	}
	if apiError.Title == "" {
		apiError.Title = http.StatusText(resp.StatusCode)
	}
	return apiError
}
