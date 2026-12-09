package kumomta_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
	"github.com/meghrazchi/concord/internal/core/verp"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

const (
	orgID model.OrgID     = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	msgID model.MessageID = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	body                  = "From: billing@acme.com\r\nSubject: hi\r\n\r\nhello {{ name }}\r\n"
)

type injected struct {
	EnvelopeSender  string `json:"envelope_sender"`
	Content         string `json:"content"`
	TemplateDialect string `json:"template_dialect"`
	Recipients      []struct {
		Email string `json:"email"`
	} `json:"recipients"`
	auth string
}

// kumo is a fake KumoMTA injection endpoint. respond picks the reply for
// each recipient.
type kumo struct {
	mu      sync.Mutex
	got     []injected
	calls   atomic.Int32
	respond func(n int32, rcpt string) (int, string)
}

func (k *kumo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := k.calls.Add(1)
	if r.URL.Path != kumomta.InjectPath || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var in injected
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	in.auth = r.Header.Get("Authorization")
	k.mu.Lock()
	k.got = append(k.got, in)
	k.mu.Unlock()
	status, out := http.StatusOK, `{"success_count":1,"fail_count":0,"failed_recipients":[],"errors":[]}`
	if k.respond != nil {
		status, out = k.respond(n, in.Recipients[0].Email)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(out))
}

func codec(t *testing.T) *verp.Codec {
	t.Helper()
	c, err := verp.New(bytes.Repeat([]byte("s"), 32))
	require.NoError(t, err)
	return c
}

func newInjector(t *testing.T, k *kumo, mutate ...func(*kumomta.Config)) *kumomta.Injector {
	t.Helper()
	srv := httptest.NewServer(k)
	t.Cleanup(srv.Close)
	cfg := kumomta.Config{
		URL: srv.URL + "/", Token: "tok", AllowInsecure: true, Codec: codec(t),
		Backoff: func(int) time.Duration { return 0 },
	}
	for _, m := range mutate {
		m(&cfg)
	}
	inj, err := kumomta.New(cfg)
	require.NoError(t, err)
	return inj
}

func envelope(to ...string) transport.Envelope {
	pos := make([]int, len(to))
	for i := range pos {
		pos[i] = i + 2
	}
	return transport.Envelope{
		From: "billing@Acme.com", To: to, OrgID: orgID, MessageID: msgID,
		Stream: model.StreamMarketing, Tier: model.TrustVerified, Positions: pos, Domain: "Acme.com",
	}
}

func TestSendInjectsEachRecipientWithVERP(t *testing.T) {
	t.Parallel()
	k := &kumo{}
	inj := newInjector(t, k)
	res, err := inj.Send(t.Context(), envelope("a@example.org", "b@example.org"), []byte(body))
	require.NoError(t, err)
	require.Len(t, res, 2)
	for i, r := range res {
		assert.Equal(t, transport.OutcomeSent, r.Outcome)
		assert.Equal(t, 250, r.Code)
		assert.Equal(t, []string{"a@example.org", "b@example.org"}[i], r.Recipient)
	}
	require.Len(t, k.got, 2)
	verpCodec := codec(t)
	seen := map[string]int{}
	for _, in := range k.got {
		assert.Equal(t, "Bearer tok", in.auth)
		assert.Equal(t, "Static", in.TemplateDialect, "the signed message must not be templated")
		require.Len(t, in.Recipients, 1)
		assert.True(t, strings.HasSuffix(in.Content, body), "content is the signed message, unchanged")
		assert.True(t, strings.HasPrefix(in.Content,
			"X-Concord-Tenant: "+string(orgID)+"\r\nX-Concord-Pool: mkt\r\nX-Concord-Stream: marketing\r\n"))
		local, host, ok := strings.Cut(in.EnvelopeSender, "@")
		require.True(t, ok)
		assert.Equal(t, "bounce.acme.com", host, "aligned return path")
		assert.LessOrEqual(t, len(local), 64)
		tok, err := verpCodec.Decode(in.EnvelopeSender)
		require.NoError(t, err)
		assert.Equal(t, orgID, tok.OrgID)
		assert.Equal(t, msgID, tok.MessageID)
		seen[in.Recipients[0].Email] = tok.Recipient
	}
	assert.Equal(t, map[string]int{"a@example.org": 2, "b@example.org": 3}, seen)
}

func TestSendBasicAuth(t *testing.T) {
	t.Parallel()
	k := &kumo{}
	inj := newInjector(t, k, func(c *kumomta.Config) { c.Token, c.Username, c.Password = "", "u", "p" })
	_, err := inj.Send(t.Context(), envelope("a@example.org"), []byte(body))
	require.NoError(t, err)
	assert.Equal(t, "Basic dTpw", k.got[0].auth)
}

func TestSendRetriesOnlySafeFailures(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		status  []int
		calls   int32
		wantErr bool
	}{
		{"503 then ok", []int{503, 200}, 2, false},
		{"429 then ok", []int{429, 200}, 2, false},
		{"503 exhausted", []int{503, 503, 503, 503}, 3, true},
		{"500 not retried", []int{500, 200}, 1, true},
		{"502 not retried", []int{502, 200}, 1, true},
		{"401 not retried", []int{401, 200}, 1, true},
		// A wrong URL or KumoMTA version is a platform fault: unavailable
		// (the outbox retries), never a bounce.
		{"404 unavailable", []int{404, 200}, 1, true},
		{"405 unavailable", []int{405, 200}, 1, true},
		{"409 unavailable", []int{409, 200}, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k := &kumo{respond: func(n int32, _ string) (int, string) {
				s := tc.status[n-1]
				if s == 200 {
					return 200, `{"success_count":1,"fail_count":0}`
				}
				return s, "nope"
			}}
			res, err := newInjector(t, k).Send(t.Context(), envelope("a@example.org"), []byte(body))
			assert.Equal(t, tc.calls, k.calls.Load())
			if tc.wantErr {
				require.ErrorIs(t, err, model.ErrUnavailable)
				require.ErrorIs(t, err, kumomta.ErrUnreachable)
				assert.Nil(t, res)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, transport.OutcomeSent, res[0].Outcome)
		})
	}
}

func TestSendPerRecipientOutcomes(t *testing.T) {
	t.Parallel()
	k := &kumo{respond: func(_ int32, rcpt string) (int, string) {
		switch rcpt {
		case "policy@example.org":
			return 200, `{"success_count":0,"fail_count":1,"failed_recipients":["policy@example.org"],"errors":["policy@example.org: 550 5.7.1 tenant suspended"]}`
		case "later@example.org":
			return 200, `{"success_count":0,"fail_count":1,"errors":["later@example.org: 451 try again"]}`
		case "odd@example.org":
			return 200, `{"success_count":0,"fail_count":1,"errors":["odd@example.org: lua error"]}`
		case "none@example.org":
			return 200, `{"success_count":0,"fail_count":1}`
		case "bad@example.org":
			return 422, "template error"
		case "down@example.org":
			return 504, "gateway timeout"
		case "route@example.org":
			return 404, "no such route"
		case "big@example.org":
			return 413, "too large"
		case "garbage@example.org":
			return 200, "not json"
		}
		return 200, `{"success_count":1,"fail_count":0}`
	}}
	to := []string{
		"ok@example.org", "policy@example.org", "later@example.org", "odd@example.org",
		"none@example.org", "bad@example.org", "down@example.org", "garbage@example.org",
		"route@example.org", "big@example.org",
	}
	res, err := newInjector(t, k).Send(t.Context(), envelope(to...), []byte(body))
	require.NoError(t, err)
	got := map[string]transport.Result{}
	for _, r := range res {
		got[r.Recipient] = r
	}
	assert.Equal(t, transport.OutcomeSent, got["ok@example.org"].Outcome)
	assert.Equal(t, transport.Result{Recipient: "policy@example.org", Outcome: transport.OutcomeBounced, Code: 550, Enhanced: "5.7.1", Detail: "tenant suspended"}, got["policy@example.org"])
	assert.Equal(t, transport.Result{Recipient: "later@example.org", Outcome: transport.OutcomeDeferred, Code: 451, Detail: "try again"}, got["later@example.org"])
	assert.Equal(t, transport.Result{Recipient: "odd@example.org", Outcome: transport.OutcomeDeferred, Detail: "lua error"}, got["odd@example.org"])
	assert.Equal(t, transport.OutcomeDeferred, got["none@example.org"].Outcome)
	assert.Equal(t, transport.Result{Recipient: "bad@example.org", Outcome: transport.OutcomeBounced, Code: 554, Enhanced: "5.3.0", Detail: "kumomta refused the injection (http 422)"}, got["bad@example.org"])
	assert.Equal(t, transport.OutcomeDeferred, got["down@example.org"].Outcome, "an unreachable recipient is deferred when others were taken")
	assert.Contains(t, got["down@example.org"].Detail, "http 504")
	assert.Equal(t, transport.OutcomeDeferred, got["route@example.org"].Outcome, "a wrong URL never bounces the recipient")
	assert.Contains(t, got["route@example.org"].Detail, "CONCORD_KUMOMTA_URL")
	assert.Equal(t, transport.OutcomeBounced, got["big@example.org"].Outcome, "a message too large for KumoMTA cannot succeed")
	assert.Equal(t, transport.OutcomeDeferred, got["garbage@example.org"].Outcome)
}

func TestSendConnectionRefusedIsRetriedThenUnavailable(t *testing.T) {
	t.Parallel()
	url := "http://kumomta.invalid:8000"
	var waits atomic.Int32
	inj, err := kumomta.New(kumomta.Config{URL: url, Codec: codec(t), Client: testnet.RefusingHTTPClient(), Backoff: func(int) time.Duration {
		waits.Add(1)
		return time.Millisecond
	}})
	require.NoError(t, err)
	_, err = inj.Send(t.Context(), envelope("a@example.org"), []byte(body))
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Contains(t, err.Error(), "dial failed")
	assert.NotContains(t, err.Error(), url, "errors never carry the URL")
	assert.Equal(t, int32(kumomta.DefaultMaxAttempts-1), waits.Load())
}

func TestSendTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	inj, err := kumomta.New(kumomta.Config{URL: srv.URL, Codec: codec(t), Timeout: 20 * time.Millisecond})
	require.NoError(t, err)
	_, err = inj.Send(t.Context(), envelope("a@example.org"), []byte(body))
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Contains(t, err.Error(), "timeout")
}

func TestSendCanceledDuringBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	k := &kumo{respond: func(int32, string) (int, string) {
		cancel() // the caller gives up while the injector waits to retry
		return 503, "busy"
	}}
	inj := newInjector(t, k, func(c *kumomta.Config) { c.Backoff = func(int) time.Duration { return time.Hour } })
	_, err := inj.Send(ctx, envelope("a@example.org"), []byte(body))
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, int32(1), k.calls.Load())
}

func TestSendRejectsIncompleteEnvelope(t *testing.T) {
	t.Parallel()
	inj := newInjector(t, &kumo{})
	cases := map[string]transport.Envelope{
		"no recipients": {From: "a@acme.com", OrgID: orgID, MessageID: msgID, Domain: "acme.com"},
		"no positions":  {From: "a@acme.com", To: []string{"x@example.org"}, OrgID: orgID, MessageID: msgID, Domain: "acme.com"},
		"no org":        {From: "a@acme.com", To: []string{"x@example.org"}, MessageID: msgID, Positions: []int{0}, Domain: "acme.com"},
		"no domain":     {From: "a@acme.com", To: []string{"x@example.org"}, OrgID: orgID, MessageID: msgID, Positions: []int{0}},
		"bad domain":    {From: "a@acme.com", To: []string{"x@example.org"}, OrgID: orgID, MessageID: msgID, Positions: []int{0}, Domain: "a@acme.com"},
		"bad position":  {From: "a@acme.com", To: []string{"x@example.org"}, OrgID: orgID, MessageID: msgID, Positions: []int{999}, Domain: "acme.com"},
	}
	for name, env := range cases {
		_, err := inj.Send(t.Context(), env, []byte(body))
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

// TestSendReturnPathUsesVerifiedDomain guards alignment: From may be on a
// subdomain of the verified domain, but only bounce.<verified domain> is
// published as the return-path CNAME.
func TestSendReturnPathUsesVerifiedDomain(t *testing.T) {
	t.Parallel()
	k := &kumo{}
	inj := newInjector(t, k)
	env := envelope("a@example.org")
	env.From = "news@mail.acme.com"
	env.Domain = "acme.com."
	_, err := inj.Send(t.Context(), env, []byte(body))
	require.NoError(t, err)
	require.Len(t, k.got, 1)
	_, host, _ := strings.Cut(k.got[0].EnvelopeSender, "@")
	assert.Equal(t, "bounce.acme.com", host)
}

// TestSendBadReturnPathInjectsNothing guards against injections left
// running after Send returns: every return path is built first.
func TestSendBadReturnPathInjectsNothing(t *testing.T) {
	t.Parallel()
	k := &kumo{}
	inj := newInjector(t, k)
	env := envelope("a@example.org", "b@example.org", "c@example.org")
	env.Positions[2] = 999
	_, err := inj.Send(t.Context(), env, []byte(body))
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Zero(t, k.calls.Load(), "no recipient was injected")
}

func TestNewValidates(t *testing.T) {
	t.Parallel()
	verpCodec := codec(t)
	cases := map[string]kumomta.Config{
		"no url":        {Codec: verpCodec},
		"bad scheme":    {URL: "ftp://kumo", Codec: verpCodec},
		"query":         {URL: "https://kumo?x=1", Codec: verpCodec},
		"no codec":      {URL: "https://kumo"},
		"both auths":    {URL: "https://kumo", Codec: verpCodec, Token: "t", Username: "u"},
		"token on http": {URL: "http://kumo", Codec: verpCodec, Token: "t"},
		"basic on http": {URL: "http://kumo", Codec: verpCodec, Username: "u", Password: "p"},
	}
	for name, cfg := range cases {
		_, err := kumomta.New(cfg)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	_, err := kumomta.New(kumomta.Config{URL: "https://kumo:8000", Codec: verpCodec, Token: "t"})
	require.NoError(t, err)
	_, err = kumomta.New(kumomta.Config{URL: "http://kumo:8000", Codec: verpCodec})
	require.NoError(t, err, "plain http without credentials is allowed (cluster-internal)")
}

func TestPoolFor(t *testing.T) {
	t.Parallel()
	assert.Equal(t, kumomta.PoolProbation, kumomta.PoolFor(model.TrustProbation, model.StreamMarketing))
	assert.Equal(t, kumomta.PoolDedicated, kumomta.PoolFor(model.TrustEnterpriseDedicated, model.StreamTransactional))
	assert.Equal(t, kumomta.PoolMkt, kumomta.PoolFor(model.TrustVerified, model.StreamMarketing))
	assert.Equal(t, kumomta.PoolTx, kumomta.PoolFor(model.TrustVerified, model.StreamTransactional))
	// Anything not verified falls back to probation, never to a shared
	// pool with a better reputation.
	for _, tier := range []model.TrustTier{model.TrustSuspended, "", "gold"} {
		for _, stream := range []model.Stream{model.StreamTransactional, model.StreamMarketing, ""} {
			assert.Equal(t, kumomta.PoolProbation, kumomta.PoolFor(tier, stream), "%q %q", tier, stream)
		}
	}
	assert.Equal(t, kumomta.PoolTx, kumomta.PoolFor(model.TrustVerified, ""))
}
