package concord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKey = "concord_live_abcdef123456_" + "0123456789012345678901234567890123456789012345678901"

type sleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d = append(s.d, d)
	return nil
}

func newClient(t *testing.T, h http.Handler, opts ...Option) (*Client, *sleeps) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	sl := &sleeps{}
	opts = append([]Option{WithBaseURL(srv.URL), WithSleeper(sl.sleep)}, opts...)
	c, err := New(testKey, opts...)
	require.NoError(t, err)
	return c, sl
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problemJSON(w http.ResponseWriter, status int, reason, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("X-Request-Id", "req_hdr")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "https://docs.concord.example/errors/x", "title": "T", "status": status,
		"reason": reason, "detail": detail, "field": "to", "request_id": "req_123",
	})
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		key  string
		opts []Option
		ok   bool
	}{
		{"default", testKey, nil, true},
		{"empty key", " ", nil, false},
		{"bad url", testKey, []Option{WithBaseURL("::")}, false},
		{"no host", testKey, []Option{WithBaseURL("https://")}, false},
		{"ftp", testKey, []Option{WithBaseURL("ftp://x")}, false},
		{"http remote refused", testKey, []Option{WithBaseURL("http://api.example.com")}, false},
		{"http remote allowed", testKey, []Option{WithBaseURL("http://api.example.com"), WithAllowInsecureHTTP()}, true},
		{"http localhost", testKey, []Option{WithBaseURL("http://localhost:8080/")}, true},
		{"http loopback ip", testKey, []Option{WithBaseURL("http://127.0.0.1:8080")}, true},
		{"options", testKey, []Option{WithRetry(-3), WithUserAgent("x"), WithHTTPClient(http.DefaultClient), WithAutoIdempotency(false)}, true}, // shared-transport-ok: the client is only constructed, never dials
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, err := New(tc.key, tc.opts...)
			if tc.ok {
				require.NoError(t, err)
				require.NotNil(t, c)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestKeyRedaction(t *testing.T) {
	t.Parallel()
	client, err := New(testKey)
	require.NoError(t, err)
	secretPart := testKey[len("concord_live_abcdef123456_"):]
	var buf strings.Builder
	l := slog.New(slog.NewTextHandler(&buf, nil))
	l.Info("client", "c", client, "key", *client.apiKey)
	jsonKey, _ := json.Marshal(*client.apiKey)
	for _, s := range []string{
		client.String(), fmt.Sprintf("%v %+v %#v %s %q %d", client, client, client, client, client, client), fmt.Sprintf("%v %+v %#v %v", *client, *client, client.apiKey, client.apiKey),
		client.String(), client.GoString(), buf.String(), string(jsonKey), CreatedCredential{Secret: testKey}.String(),
	} {
		assert.NotContains(t, s, secretPart)
		assert.NotContains(t, s, "abcdef123456")
	}
	assert.Contains(t, client.String(), "[REDACTED]")
}

func TestHeadersAndSend(t *testing.T) {
	t.Parallel()
	var got *http.Request
	var gotBody SendRequest
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		writeJSON(w, 202, SendResponse{
			MessageID: "msg_1", Status: "queued", Accepted: []string{"a@b.com"},
			Rejected: []Rejection{{Email: "x@y.com", Reason: "SUPPRESSED"}},
		})
	}), WithUserAgent("test-agent"))
	res, err := client.Send(t.Context(), &SendRequest{From: "f@acme.com", To: []string{"a@b.com"}, Subject: "s", Text: "t", Tags: []string{"x"}})
	require.NoError(t, err)
	assert.Equal(t, "msg_1", res.MessageID)
	assert.Equal(t, "SUPPRESSED", res.Rejected[0].Reason)
	assert.Equal(t, "/v1/send/transactional", got.URL.Path)
	assert.Equal(t, "Bearer "+testKey, got.Header.Get("Authorization"))
	assert.Equal(t, "test-agent", got.Header.Get("User-Agent"))
	assert.Equal(t, "application/json", got.Header.Get("Content-Type"))
	assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, got.Header.Get("Idempotency-Key"))
	assert.Equal(t, "f@acme.com", gotBody.From)

	_, err = client.Send(t.Context(), nil)
	require.Error(t, err)
}

func TestExplicitIdempotencyKey(t *testing.T) {
	t.Parallel()
	var key string
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("Idempotency-Key")
		writeJSON(w, 201, Domain{ID: "dom_1", Name: "acme.com"})
	}))
	d, err := c.CreateDomain(t.Context(), "acme.com", IdempotencyKey("my-key"))
	require.NoError(t, err)
	assert.Equal(t, "my-key", key)
	assert.Equal(t, "dom_1", d.ID)
}

func TestMethods(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	type seen struct{ method, uri string }
	var mu sync.Mutex
	var calls []seen
	var lastBody map[string]any
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, seen{r.Method, r.URL.RequestURI()})
		mu.Unlock()
		lastBody = nil
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &lastBody)
		}
		switch {
		case r.URL.Path == "/v1/messages/msg_1":
			writeJSON(w, 200, Message{ID: "msg_1", CreatedAt: now, Recipients: []Recipient{{Email: "a@b.com", Status: "delivered"}}})
		case r.URL.Path == "/v1/domains/dom_1/dns-plan":
			writeJSON(w, 200, DNSPlan{Records: []DNSRecord{{Purpose: "spf", Type: "TXT", Required: true}}})
		case r.URL.Path == "/v1/domains/dom_1/verify":
			writeJSON(w, 200, map[string]any{"domain": "acme.com", "checks": []DNSCheck{{Record: "spf", Status: "pass"}}})
		case r.URL.Path == "/v1/domains/dom_1":
			writeJSON(w, 200, Domain{ID: "dom_1", Name: "acme.com", VerifiedAt: &now})
		case r.URL.Path == "/v1/domains/dom_1/dkim/rotate" && r.Method == http.MethodPost:
			writeJSON(w, 202, DKIMRotation{
				Domain:   Domain{ID: "dom_1", Name: "acme.com"},
				DKIMKeys: []DKIMKey{{Selector: "c20261208", Algorithm: "rsa-sha256", Status: "pending", CreatedAt: &now}},
				Records:  []DNSRecord{{Purpose: "dkim", Type: "TXT", Name: "c20261208._domainkey.acme.com"}},
			})
		case r.URL.Path == "/v1/suppressions/check":
			writeJSON(w, 200, SuppressionCheck{Suppressed: true, Reason: "BOUNCE", Since: &now})
		case r.URL.Path == "/v1/suppressions" && r.Method == http.MethodPost:
			writeJSON(w, 201, Suppression{ID: "sup_1", Email: "a@b.com"})
		case strings.HasPrefix(r.URL.Path, "/v1/suppressions/") && r.Method == http.MethodDelete:
			w.WriteHeader(204)
		case r.URL.Path == "/v1/credentials" && r.Method == http.MethodPost:
			writeJSON(w, 201, CreatedCredential{Credential: Credential{ID: "key_1", Kind: "live"}, Secret: "s3cret"})
		case r.URL.Path == "/v1/credentials/key_1" && r.Method == http.MethodDelete:
			writeJSON(w, 200, Credential{ID: "key_1", RevokedAt: &now})
		case r.URL.Path == "/v1/tools" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `[{"name":"send_email"}]`)
		case r.URL.Path == "/v1/tools/send_email:invoke":
			writeJSON(w, 200, map[string]any{"content": []string{"ok"}, "is_error": true, "reason": "SUPPRESSED", "fix": "x"})
		default:
			problemJSON(w, 404, "NOT_FOUND", "nope")
		}
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	m, err := client.GetMessage(ctx, "msg_1")
	require.NoError(t, err)
	assert.Equal(t, "delivered", m.Recipients[0].Status)

	plan, err := client.DNSPlan(ctx, "dom_1")
	require.NoError(t, err)
	assert.True(t, plan.Records[0].Required)

	vr, err := client.VerifyDomain(ctx, "dom_1")
	require.NoError(t, err)
	assert.Equal(t, "acme.com", vr.Domain.Name)
	assert.Equal(t, "pass", vr.Checks[0].Status)

	rot, err := client.RotateDKIM(ctx, "dom_1", IdempotencyKey("rotate-1"))
	require.NoError(t, err)
	assert.Equal(t, "pending", rot.DKIMKeys[0].Status)
	assert.Nil(t, rot.DKIMKeys[0].ActivatedAt)
	assert.Equal(t, "c20261208._domainkey.acme.com", rot.Records[0].Name)

	d, err := client.GetDomain(ctx, "dom_1")
	require.NoError(t, err)
	assert.Equal(t, now, d.VerifiedAt.UTC())

	chk, err := client.CheckSuppression(ctx, "a+b@x.com", "transactional")
	require.NoError(t, err)
	assert.True(t, chk.Suppressed)

	s, err := client.CreateSuppression(ctx, &CreateSuppressionRequest{Email: "a@b.com", Reason: "manual"})
	require.NoError(t, err)
	assert.Equal(t, "sup_1", s.ID)
	assert.Equal(t, "a@b.com", lastBody["email"])

	require.NoError(t, client.DeleteSuppression(ctx, "a@b.com", "marketing"))
	require.NoError(t, client.DeleteSuppression(ctx, "a@b.com", ""))

	cc, err := client.CreateCredential(ctx, &CreateCredentialRequest{Name: "n", Kind: "live", Scopes: []string{"send"}})
	require.NoError(t, err)
	assert.Equal(t, "s3cret", cc.Secret)
	assert.NotContains(t, cc.String(), "s3cret")

	cr, err := client.RevokeCredential(ctx, "key_1")
	require.NoError(t, err)
	assert.NotNil(t, cr.RevokedAt)

	tools, err := client.ListTools(ctx, "anthropic")
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"send_email"}]`, string(tools))
	_, err = client.ListTools(ctx, "")
	require.NoError(t, err)

	tr, err := client.InvokeTool(ctx, "send_email", map[string]any{"to": "a@b.com"})
	require.NoError(t, err)
	assert.True(t, tr.IsError)
	assert.Equal(t, "SUPPRESSED", tr.Reason)
	assert.JSONEq(t, `{"to":"a@b.com"}`, mustJSON(t, lastBody["input"]))
	_, err = client.InvokeTool(ctx, "send_email", nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, mustJSON(t, lastBody["input"]))

	mu.Lock()
	defer mu.Unlock()
	uris := make([]string, len(calls))
	for i, cl := range calls {
		uris[i] = cl.method + " " + cl.uri
	}
	assert.Contains(t, uris, "GET /v1/suppressions/check?email=a%2Bb%40x.com&stream=transactional")
	assert.Contains(t, uris, "DELETE /v1/suppressions/a@b.com?stream=marketing")
	assert.Contains(t, uris, "GET /v1/tools?format=anthropic")
	assert.Contains(t, uris, "POST /v1/tools/send_email:invoke")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestValidationOfEmptyArguments(t *testing.T) {
	t.Parallel()
	client, err := New(testKey)
	require.NoError(t, err)
	ctx := t.Context()
	_, errGet := client.GetMessage(ctx, "")
	_, errList := client.ListEvents(ctx, "", nil)
	_, errCreate := client.CreateDomain(ctx, "")
	_, e4 := client.GetDomain(ctx, "")
	_, e5 := client.DNSPlan(ctx, "")
	_, e6 := client.VerifyDomain(ctx, "")
	_, e7 := client.CreateSuppression(ctx, nil)
	e8 := client.DeleteSuppression(ctx, "", "")
	_, e9 := client.CheckSuppression(ctx, "", "")
	_, e10 := client.CreateCredential(ctx, nil)
	_, e11 := client.RevokeCredential(ctx, "")
	_, e12 := client.InvokeTool(ctx, "", nil)
	_, e13 := client.RotateDKIM(ctx, "")
	errs := []error{errGet, errList, errCreate, e4, e5, e6, e7, e8, e9, e10, e11, e12, e13}
	for i, e := range errs {
		require.Error(t, e, "case %d", i)
	}
}

func TestErrorDecoding(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		status   int
		reason   string
		sentinel *Error
		other    *Error
	}{
		{"suppressed", 422, "SUPPRESSED", ErrSuppressed, ErrNotFound},
		{"not found", 404, "NOT_FOUND", ErrNotFound, ErrSuppressed},
		{"idem conflict", 409, "IDEMPOTENCY_CONFLICT", ErrIdempotencyConflict, ErrAlreadyExists},
		{"unauth", 401, "UNAUTHENTICATED", ErrUnauthenticated, ErrUnauthorizedScope},
		{"reason added after this client was built", 409, "REASON_FROM_A_NEWER_API", &Error{Status: 409}, ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				problemJSON(w, tc.status, tc.reason, "do the thing")
			}))
			_, err := c.GetMessage(t.Context(), "msg_1")
			require.Error(t, err)
			var apiErr *Error
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tc.status, apiErr.Status)
			assert.Equal(t, tc.reason, apiErr.Reason)
			assert.Equal(t, "to", apiErr.Field)
			assert.Equal(t, "req_123", apiErr.RequestID)
			assert.Equal(t, "do the thing", apiErr.Detail)
			require.ErrorIs(t, err, tc.sentinel)
			require.NotErrorIs(t, err, tc.other)
			assert.Contains(t, err.Error(), "req_123")
			assert.Contains(t, err.Error(), "(field to)")
			assert.NotContains(t, err.Error(), "abcdef123456")
		})
	}
}

func TestErrorIsByStatusAndNonProblemBody(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-Id", "req_x")
		w.WriteHeader(502)
		_, _ = io.WriteString(w, "<html>bad gateway secret-body</html>")
	}))
	_, err := c.GetMessage(t.Context(), "m")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 502, e.Status)
	assert.Empty(t, e.Reason)
	assert.Equal(t, "req_x", e.RequestID)
	assert.NotContains(t, err.Error(), "secret-body")
	require.ErrorIs(t, err, &Error{Status: 502})
	require.NotErrorIs(t, err, &Error{})
	assert.False(t, e.Is(errors.New("x")))
	assert.False(t, e.Is((*Error)(nil)))
	assert.False(t, e.Temporary())
	assert.True(t, (&Error{Status: 429}).Temporary())
	assert.Contains(t, (&Error{Status: 400, Title: "Bad"}).Error(), "Bad")
}

func TestDecodeFailure(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "not json")
	}))
	_, err := c.GetMessage(t.Context(), "m")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode response")
}

func TestRetryHonorsRetryAfter(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	var keys []string
	var mu sync.Mutex
	client, recordedSleeps := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		switch n.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "7")
			problemJSON(w, 429, "RATE_LIMITED", "slow")
		case 2:
			w.Header().Set("Retry-After", time.Now().Add(20*time.Second).UTC().Format(http.TimeFormat))
			problemJSON(w, 503, "UNAVAILABLE", "down")
		default:
			writeJSON(w, 202, SendResponse{MessageID: "msg_ok"})
		}
	}), WithRetry(3))
	res, err := client.Send(t.Context(), &SendRequest{From: "a@b.com", To: []string{"c@d.com"}})
	require.NoError(t, err)
	assert.Equal(t, "msg_ok", res.MessageID)
	require.Len(t, recordedSleeps.d, 2)
	assert.Equal(t, 7*time.Second, recordedSleeps.d[0])
	assert.InDelta(t, 20*time.Second, recordedSleeps.d[1], float64(2*time.Second))
	require.Len(t, keys, 3)
	assert.NotEmpty(t, keys[0])
	assert.Equal(t, keys[0], keys[1], "same key across retries")
	assert.Equal(t, keys[0], keys[2])
}

func TestRetryBackoffWithoutHeaderAndExhaustion(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	client, recordedSleeps := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		problemJSON(w, 503, "UNAVAILABLE", "down")
	}), WithRetry(2))
	_, err := client.GetDomain(t.Context(), "dom_1")
	require.ErrorIs(t, err, ErrUnavailable)
	assert.EqualValues(t, 3, n.Load())
	require.Len(t, recordedSleeps.d, 2)
	assert.GreaterOrEqual(t, recordedSleeps.d[0], baseBackoff/2)
	assert.LessOrEqual(t, recordedSleeps.d[0], baseBackoff)
	assert.GreaterOrEqual(t, recordedSleeps.d[1], baseBackoff)
	assert.LessOrEqual(t, recordedSleeps.d[1], 2*baseBackoff)
}

func TestNoRetryCases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		hdr    string
		opts   []Option
		call   func(*Client) error
		want   int32
	}{
		{"400 not retried", 400, "", nil, func(c *Client) error { _, err := c.GetDomain(context.Background(), "d"); return err }, 1},
		{"500 not retried", 500, "", nil, func(c *Client) error { _, err := c.GetDomain(context.Background(), "d"); return err }, 1},
		{"retries disabled", 429, "1", []Option{WithRetry(0)}, func(c *Client) error { _, err := c.GetDomain(context.Background(), "d"); return err }, 1},
		{"retry-after too long", 429, "3600", nil, func(c *Client) error { _, err := c.GetDomain(context.Background(), "d"); return err }, 1},
		{"post without key", 503, "1", []Option{WithAutoIdempotency(false)}, func(c *Client) error {
			_, err := c.Send(context.Background(), &SendRequest{From: "a@b.com"})
			return err
		}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var n atomic.Int32
			var sawKey atomic.Bool
			client, recordedSleeps := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				if r.Header.Get("Idempotency-Key") != "" {
					sawKey.Store(true)
				}
				if tc.hdr != "" {
					w.Header().Set("Retry-After", tc.hdr)
				}
				problemJSON(w, tc.status, "X", "d")
			}), tc.opts...)
			require.Error(t, tc.call(client))
			assert.Equal(t, tc.want, n.Load())
			assert.Empty(t, recordedSleeps.d)
			assert.False(t, sawKey.Load() && tc.name == "post without key")
		})
	}
}

func TestPostWithoutAutoKeyButExplicitKeyRetries(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	c, sl := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 1 {
			problemJSON(w, 503, "UNAVAILABLE", "x")
			return
		}
		writeJSON(w, 202, SendResponse{MessageID: "m"})
	}), WithAutoIdempotency(false))
	_, err := c.Send(t.Context(), &SendRequest{From: "a@b.com"}, IdempotencyKey("k1"))
	require.NoError(t, err)
	assert.Len(t, sl.d, 1)
}

func TestNetworkErrorRetryAndRedaction(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if n.Add(1) < 3 {
			return nil, errors.New("connection reset")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"suppressed":false}`)), Header: http.Header{}}, nil
	})
	sl := &sleeps{}
	c, err := New(testKey, WithHTTPClient(&http.Client{Transport: rt}), WithSleeper(sl.sleep))
	require.NoError(t, err)
	res, err := c.CheckSuppression(t.Context(), "pii@example.com", "")
	require.NoError(t, err)
	assert.False(t, res.Suppressed)
	assert.Len(t, sl.d, 2)

	always := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("boom") })
	c, err = New(testKey, WithHTTPClient(&http.Client{Transport: always}), WithSleeper(sl.sleep), WithRetry(1))
	require.NoError(t, err)
	_, err = c.CheckSuppression(t.Context(), "pii@example.com", "")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "pii@example.com", "query strings must not leak into errors")
	assert.Contains(t, err.Error(), "boom")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestContextCancelStopsRetry(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		problemJSON(w, 503, "UNAVAILABLE", "x")
	}), WithSleeper(func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}))
	_, err := client.GetDomain(ctx, "d")
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualValues(t, 1, n.Load())

	_, err = client.GetDomain(ctx, "d")
	require.ErrorIs(t, err, context.Canceled)
}

func TestSleepCtx(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, sleepCtx(ctx, time.Hour), context.Canceled)
	require.NoError(t, sleepCtx(t.Context(), time.Millisecond))
}

func TestHelpers(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	assert.Equal(t, time.Duration(0), parseRetryAfter("", now))
	assert.Equal(t, time.Duration(0), parseRetryAfter("-5", now))
	assert.Equal(t, 3*time.Second, parseRetryAfter("3", now))
	assert.Equal(t, time.Duration(0), parseRetryAfter("junk", now))
	assert.Equal(t, time.Duration(0), parseRetryAfter(now.Add(-time.Hour).UTC().Format(http.TimeFormat), now))
	assert.Equal(t, time.Minute, parseRetryAfter(now.Add(time.Minute).UTC().Format(http.TimeFormat), now))
	for a := range 40 {
		d := backoff(a)
		assert.LessOrEqual(t, d, maxBackoff)
		assert.Positive(t, d)
	}
	u1, err := newUUIDv4()
	require.NoError(t, err)
	u2, _ := newUUIDv4()
	assert.NotEqual(t, u1, u2)
}

func TestDomainUnmarshal(t *testing.T) {
	t.Parallel()
	var d Domain
	require.NoError(t, json.Unmarshal([]byte(`"acme.com"`), &d))
	assert.Equal(t, "acme.com", d.Name)
	require.NoError(t, json.Unmarshal([]byte(`{"id":"dom_1","name":"x.com"}`), &d))
	assert.Equal(t, "dom_1", d.ID)
	require.Error(t, json.Unmarshal([]byte(`12`), &d))
}

func pagedServer(t *testing.T, total, perPage int) (*Client, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var queries []string
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		start := 0
		if cur := r.URL.Query().Get("cursor"); cur != "" {
			_, _ = fmt.Sscanf(cur, "c%d", &start)
		}
		end := min(start+perPage, total)
		next := ""
		if end < total {
			next = fmt.Sprintf("c%d", end)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/events"):
			var items []Event
			for i := start; i < end; i++ {
				items = append(items, Event{ID: fmt.Sprintf("evt_%d", i)})
			}
			writeJSON(w, 200, Page[Event]{Data: items, NextCursor: next})
		case r.URL.Path == "/v1/domains":
			var items []Domain
			for i := start; i < end; i++ {
				items = append(items, Domain{ID: fmt.Sprintf("dom_%d", i)})
			}
			writeJSON(w, 200, Page[Domain]{Data: items, NextCursor: next})
		case r.URL.Path == "/v1/suppressions":
			var items []Suppression
			for i := start; i < end; i++ {
				items = append(items, Suppression{ID: fmt.Sprintf("sup_%d", i)})
			}
			writeJSON(w, 200, Page[Suppression]{Data: items, NextCursor: next})
		case r.URL.Path == "/v1/credentials":
			var items []Credential
			for i := start; i < end; i++ {
				items = append(items, Credential{ID: fmt.Sprintf("key_%d", i)})
			}
			writeJSON(w, 200, Page[Credential]{Data: items, NextCursor: next})
		}
	}))
	return client, &queries
}

func TestIterators(t *testing.T) {
	t.Parallel()
	client, queries := pagedServer(t, 5, 2)
	ctx := t.Context()

	var ids []string
	for d, err := range client.Domains(ctx, &ListOptions{Limit: 2}) {
		require.NoError(t, err)
		ids = append(ids, d.ID)
	}
	assert.Equal(t, []string{"dom_0", "dom_1", "dom_2", "dom_3", "dom_4"}, ids)

	ids = nil
	for e, err := range client.Events(ctx, "msg_1", nil) {
		require.NoError(t, err)
		ids = append(ids, e.ID)
	}
	assert.Len(t, ids, 5)

	ids = nil
	for s, err := range client.Suppressions(ctx, &SuppressionListOptions{Email: "a@b.com", Stream: "tx"}) {
		require.NoError(t, err)
		ids = append(ids, s.ID)
	}
	assert.Len(t, ids, 5)

	ids = nil
	for k, err := range client.Credentials(ctx, &CredentialListOptions{IncludeRevoked: true}) {
		require.NoError(t, err)
		ids = append(ids, k.ID)
	}
	assert.Len(t, ids, 5)

	// Early break stops fetching.
	before := len(*queries)
	for range client.Domains(ctx, nil) {
		break
	}
	assert.Len(t, *queries, before+1)

	assert.Contains(t, strings.Join(*queries, "|"), "email=a%40b.com")
	assert.Contains(t, strings.Join(*queries, "|"), "include_revoked=true")
	assert.Contains(t, strings.Join(*queries, "|"), "cursor=c2")
	assert.Contains(t, strings.Join(*queries, "|"), "limit=2")

	page, err := client.ListDomains(ctx, &ListOptions{Limit: 3, Cursor: "c3"})
	require.NoError(t, err)
	assert.Len(t, page.Data, 2)
	assert.Empty(t, page.NextCursor)
}

func TestIteratorErrorAndStuckCursor(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problemJSON(w, 403, "UNAUTHORIZED_SCOPE", "no")
	}))
	n := 0
	for _, err := range c.Domains(t.Context(), nil) {
		n++
		require.ErrorIs(t, err, ErrUnauthorizedScope)
	}
	assert.Equal(t, 1, n)

	var calls atomic.Int32
	c2, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeJSON(w, 200, Page[Domain]{Data: []Domain{{ID: "d"}}, NextCursor: "same"})
	}))
	count := 0
	for range c2.Domains(t.Context(), nil) {
		count++
	}
	assert.Equal(t, 2, count, "second page repeats the cursor and ends the loop")
	assert.EqualValues(t, 2, calls.Load())
}

func Example() {
	c, err := New("concord_test_abcdef123456_0123456789012345678901234567890123456789012345678901")
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(c)
	// Output: concord.Client{baseURL: https://api.concord.example, apiKey: [REDACTED]}
}

func ExampleClient_RotateDKIM() {
	c, err := New("concord_test_abcdef123456_0123456789012345678901234567890123456789012345678901")
	if err != nil {
		fmt.Println(err)
		return
	}
	rot, err := c.RotateDKIM(context.Background(), "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V", IdempotencyKey("rotate-2026-12"))
	if err != nil {
		var apiErr *Error
		if errors.As(err, &apiErr) && apiErr.Reason == "ALREADY_EXISTS" {
			fmt.Println("a rotation is already pending")
		}
		return
	}
	for _, r := range rot.Records {
		if r.Purpose == "dkim" {
			fmt.Println(r.Name, r.Value)
		}
	}
}

func FuzzParseRetryAfter(f *testing.F) {
	f.Add("5")
	f.Add("27700000000") // overflowed time.Duration before saturation
	f.Add("Wed, 21 Oct 2026 07:28:00 GMT")
	f.Add("")
	f.Fuzz(func(t *testing.T, s string) {
		if d := parseRetryAfter(s, time.Unix(0, 0)); d < 0 {
			t.Fatalf("negative duration for %q", s)
		}
	})
}

func TestParseRetryAfterSaturates(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"27700000000", "9223372036854775807"} {
		d := parseRetryAfter(v, time.Unix(0, 0))
		assert.Equal(t, time.Duration(math.MaxInt64), d, v)
		assert.Greater(t, d, maxRetryAfter, "never retried")
	}
}

func TestOpenDomainDispute(t *testing.T) {
	t.Parallel()
	var got map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/domain-disputes", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		writeJSON(w, 201, map[string]any{
			"id": "dsp_1", "name": "acme.com", "status": "open", "created_at": "2026-12-16T09:00:00Z", "resolved_at": nil,
			"record": map[string]any{"purpose": "OWNERSHIP", "type": "TXT", "name": "_concord.acme.com", "value": "concord-verify=tok", "ttl": 300, "required": true},
		})
	})
	client, _ := newClient(t, mux)
	dispute, err := client.OpenDomainDispute(t.Context(), &OpenDomainDisputeRequest{Name: "acme.com", Contact: "ops@acme.com"})
	require.NoError(t, err)
	assert.Equal(t, "dsp_1", dispute.ID)
	assert.Equal(t, "open", dispute.Status)
	assert.Nil(t, dispute.ResolvedAt)
	assert.Equal(t, "concord-verify=tok", dispute.Record.Value)
	assert.Equal(t, map[string]any{"name": "acme.com", "contact": "ops@acme.com"}, got)

	_, err = client.OpenDomainDispute(t.Context(), nil)
	require.Error(t, err)
	_, err = client.OpenDomainDispute(t.Context(), &OpenDomainDisputeRequest{Contact: "x"})
	require.Error(t, err)
}

func TestDomainFieldsOfOwnership(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/domains/dom_1", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"id": "dom_1", "name": "a.acme.com", "status": "paused", "ownership_inherited": true, "paused_reason": "ownership_lost"})
	})
	client, _ := newClient(t, mux)
	d, err := client.GetDomain(t.Context(), "dom_1")
	require.NoError(t, err)
	assert.True(t, d.OwnershipInherited)
	assert.Equal(t, "ownership_lost", d.PausedReason)
}

func TestDomainAlreadyVerifiedProblem(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/domains", func(w http.ResponseWriter, _ *http.Request) {
		problemJSON(w, 409, "DOMAIN_ALREADY_VERIFIED", "This name already belongs to a verified domain.")
	})
	client, _ := newClient(t, mux)
	_, err := client.CreateDomain(t.Context(), "acme.com")
	require.ErrorIs(t, err, ErrDomainAlreadyVerified)
}
