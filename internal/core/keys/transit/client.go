package transit

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	maxResponseBytes = 1 << 20
	// A token is replaced after tokenRenewNumerator/tokenRenewDenominator of
	// its lease, so it never expires under a request.
	tokenRenewNumerator   = 2
	tokenRenewDenominator = 3
	// shortLeaseRenewal applies when OpenBao reports no usable lease.
	shortLeaseRenewal = time.Minute
	maxBackoff        = 5 * time.Second
)

// Outcomes of one request to OpenBao, the "outcome" attribute of
// concord_keys_transit_request_duration_seconds.
const (
	outcomeOK            = "ok"
	outcomeClientError   = "client_error"
	outcomeServerError   = "server_error"
	outcomeNetworkError  = "network_error"
	outcomeInvalidAnswer = "invalid_response"
)

var errInvalidAnswer = errors.New("keys transit: OpenBao sent an unusable answer")

// statusError is an HTTP answer of OpenBao that is not a success. It carries
// the status only: error bodies are never copied into messages.
type statusError struct {
	operation string
	status    int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("keys transit: %s: OpenBao answered HTTP %d", e.operation, e.status)
}

// client talks to the OpenBao HTTP API: Kubernetes-auth login, token renewal
// by logging in again, and bounded retries.
type client struct {
	base        *url.URL
	http        *http.Client
	tokens      *tokenSource
	maxAttempts int
	backoff     time.Duration
	duration    metric.Float64Histogram
	now         func() time.Time
}

func newHTTPClient(caFile string, timeout time.Duration) (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool() // only the configured CA is then trusted
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the path is operator configuration (CONCORD_KEYS_TRANSIT_CA_FILE)
		if err != nil {
			return nil, fmt.Errorf("%w: read CA file: %w", ErrConfig, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%w: CA file holds no PEM certificate", ErrConfig)
		}
	}
	transport := &http.Transport{
		TLSClientConfig:       &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{Transport: transport, Timeout: timeout}, nil
}

// requestJSON sends one request, retrying network errors and 5xx answers with
// exponential backoff and jitter; 4xx answers are never retried. It decodes
// a success body into out.
func (c *client) requestJSON(ctx context.Context, operation, path, token string, in, out any) error {
	var lastErr error
	for attempt := range c.maxAttempts {
		if attempt > 0 {
			if err := c.sleep(ctx, attempt); err != nil {
				return err
			}
		}
		err := c.sendOnce(ctx, operation, path, token, in, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable(err) || ctx.Err() != nil {
			return err
		}
	}
	return lastErr
}

// retryable reports whether err is a transport failure or a 5xx answer.
func retryable(err error) bool {
	var status *statusError
	if errors.As(err, &status) {
		return status.status >= 500
	}
	return !errors.Is(err, errInvalidAnswer)
}

func (c *client) sleep(ctx context.Context, attempt int) error {
	delay := min(c.backoff<<(attempt-1), maxBackoff)
	delay += time.Duration(rand.Int64N(int64(delay)/2 + 1)) //nolint:gosec // G404: jitter needs no secrecy
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("keys transit: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func (c *client) sendOnce(ctx context.Context, operation, path, token string, in, out any) error {
	start := c.now()
	outcome := outcomeOK
	defer func() {
		c.duration.Record(context.WithoutCancel(ctx), c.now().Sub(start).Seconds(),
			metric.WithAttributes(attribute.String("operation", operation), attribute.String("outcome", outcome)))
	}()

	body, err := json.Marshal(in)
	if err != nil {
		outcome = outcomeInvalidAnswer
		return fmt.Errorf("keys transit: encode %s request: %w", operation, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base.JoinPath(path).String(), bytes.NewReader(body)) //nolint:gosec // G125: path is built from operator configuration (mount, key name), never from request data
	if err != nil {
		outcome = outcomeInvalidAnswer
		return fmt.Errorf("keys transit: build %s request: %w", operation, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		outcome = outcomeNetworkError
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err // drops the URL from the message
		}
		return fmt.Errorf("keys transit: %s: %w", operation, err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		outcome = outcomeNetworkError
		return fmt.Errorf("keys transit: %s: read answer: %w", operation, err)
	}
	switch {
	case resp.StatusCode >= 500:
		outcome = outcomeServerError
		return &statusError{operation: operation, status: resp.StatusCode}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		outcome = outcomeClientError
		return &statusError{operation: operation, status: resp.StatusCode}
	}
	if err := json.Unmarshal(payload, out); err != nil {
		outcome = outcomeInvalidAnswer
		return fmt.Errorf("%w: %s", errInvalidAnswer, operation)
	}
	return nil
}

// tokenSource holds the client token: static (development and tests) or
// obtained by Kubernetes-auth login and replaced before its lease ends.
type tokenSource struct {
	mu      sync.Mutex
	static  string
	token   string
	renewAt time.Time
	login   func(ctx context.Context) (token string, lease time.Duration, err error)
	now     func() time.Time
}

// get returns a valid token, logging in when there is none or its renewal
// time passed.
func (t *tokenSource) get(ctx context.Context) (string, error) {
	if t.static != "" {
		return t.static, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && t.now().Before(t.renewAt) {
		return t.token, nil
	}
	token, lease, err := t.login(ctx)
	if err != nil {
		return "", err
	}
	renewIn := lease * tokenRenewNumerator / tokenRenewDenominator
	if lease <= 0 {
		renewIn = shortLeaseRenewal
	}
	t.token, t.renewAt = token, t.now().Add(renewIn)
	return token, nil
}

// reject drops token after OpenBao refused it (revoked or expired early), so
// the next get logs in again. It reports false for a static token, which
// cannot be replaced.
func (t *tokenSource) reject(token string) bool {
	if t.static != "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token == token {
		t.token = ""
	}
	return true
}

type loginAnswer struct {
	Auth struct {
		ClientToken   string `json:"client_token"`
		LeaseDuration int64  `json:"lease_duration"`
	} `json:"auth"`
}

// kubernetesLogin returns the login function of tokenSource: it reads the
// pod's projected service account token on every login (kubelet rotates it)
// and exchanges it at auth/<authMount>/login for a client token.
func (c *client) kubernetesLogin(authMount, role, jwtPath string) func(context.Context) (string, time.Duration, error) {
	return func(ctx context.Context) (string, time.Duration, error) {
		jwt, err := os.ReadFile(jwtPath) //nolint:gosec // G304: the path is operator configuration
		if err != nil {
			return "", 0, fmt.Errorf("keys transit: read service account token: %w", err)
		}
		var answer loginAnswer
		request := map[string]string{"role": role, "jwt": string(bytes.TrimSpace(jwt))}
		if err := c.requestJSON(ctx, "login", "/v1/auth/"+authMount+"/login", "", request, &answer); err != nil {
			return "", 0, err
		}
		if answer.Auth.ClientToken == "" {
			return "", 0, fmt.Errorf("%w: login", errInvalidAnswer)
		}
		return answer.Auth.ClientToken, time.Duration(answer.Auth.LeaseDuration) * time.Second, nil
	}
}

// authorized sends a Transit request with the current token. A 403 means the
// token was revoked or expired early: it logs in again and retries once.
func (c *client) authorized(ctx context.Context, operation, path string, in, out any) error {
	for attempt := 0; ; attempt++ {
		token, err := c.tokens.get(ctx)
		if err != nil {
			return err
		}
		err = c.requestJSON(ctx, operation, path, token, in, out)
		var status *statusError
		if attempt == 0 && errors.As(err, &status) && status.status == http.StatusForbidden && c.tokens.reject(token) {
			continue
		}
		return err
	}
}
