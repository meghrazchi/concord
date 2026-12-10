package app_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

const (
	testEdgeToken   = "edge-service-token-0123456789abcdef"
	testUnsubSecret = "test-unsubscribe-secret-aaaaaaaaaaaaaaaaaaaa"
)

func edgeConfig() app.Config {
	cfg := memoryConfig()
	cfg.EdgeToken = testEdgeToken
	cfg.UnsubscribeSecrets = testUnsubSecret
	cfg.UnsubscribeBaseURL = "http://unsub.localhost:8080"
	return cfg
}

// TestEdgeOneClickEndToEnd sends a marketing message without its own
// List-Unsubscribe (accepted, because the platform adds one), then follows
// the recipient's token through the edge role into the core: GET shows the
// confirmation and changes nothing, POST suppresses the recipient on the
// marketing stream and records the event once, and a forged token gets the
// same 404 as an unknown path. The edge also serves the seed domain's
// MTA-STS policy.
func TestEdgeOneClickEndToEnd(t *testing.T) {
	t.Parallel()
	cfg := edgeConfig()
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	creds := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	auth, err := creds.Authenticate(t.Context(), bearer(&corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)
	sent, err := msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "News <news@acme.test>", To: []string{"reader@example.org"}, Stream: corev1.Stream_STREAM_MARKETING,
		Subject: "Monthly news", Text: "Hello", IdempotencyKey: "edge-e2e-1",
	}))
	require.NoError(t, err, "marketing mail without List-Unsubscribe passes: the platform adds it")

	codec, err := unsubscribe.ParseSecrets(testUnsubSecret)
	require.NoError(t, err)
	token, err := codec.Encode(unsubscribe.Token{
		OrgID: model.OrgID(auth.Msg.GetPrincipal().GetOrgId()), MessageID: model.MessageID(sent.Msg.GetMessageId()),
		Recipient: 0, Stream: model.StreamMarketing,
	})
	require.NoError(t, err)

	edge, err := httpapi.NewEdge(httpapi.EdgeOptions{
		CoreURL: srv.URL, Token: testEdgeToken, UnsubscribeHost: "unsub.localhost", HTTPClient: srv.Client(),
		Logger: logging.New(io.Discard, logging.Options{}),
	})
	require.NoError(t, err)
	call := func(method, host, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		r.Host = host
		if body != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		w := httptest.NewRecorder()
		edge.ServeHTTP(w, r)
		return w
	}
	sup := corev1connect.NewSuppressionServiceClient(srv.Client(), srv.URL)
	suppressed := func() bool {
		res, err := sup.CheckSuppression(t.Context(), bearer(&corev1.CheckSuppressionRequest{
			Email: "reader@example.org", Stream: corev1.Stream_STREAM_MARKETING,
		}))
		require.NoError(t, err)
		return res.Msg.GetSuppressed()
	}
	unsubscribedEvents := func() int {
		res, err := msgs.ListMessageEvents(t.Context(), bearer(&corev1.ListMessageEventsRequest{MessageId: sent.Msg.GetMessageId()}))
		require.NoError(t, err)
		n := 0
		for _, e := range res.Msg.GetEvents() {
			if e.GetType() == corev1.EventType_EVENT_TYPE_UNSUBSCRIBED {
				n++
			}
		}
		return n
	}

	response := call(http.MethodGet, "unsub.localhost:8080", "/u/"+token, "")
	require.Equal(t, http.StatusOK, response.Code)
	assert.False(t, suppressed(), "GET never unsubscribes")

	response = call(http.MethodPost, "unsub.localhost:8080", "/u/"+token, "List-Unsubscribe=One-Click")
	require.Equal(t, http.StatusOK, response.Code)
	assert.True(t, suppressed())
	assert.Equal(t, 1, unsubscribedEvents())

	response = call(http.MethodPost, "unsub.localhost:8080", "/u/"+token, "List-Unsubscribe=One-Click")
	require.Equal(t, http.StatusOK, response.Code, "a repeat is idempotent")
	assert.Equal(t, 1, unsubscribedEvents(), "the event is recorded once")

	tx, err := sup.CheckSuppression(t.Context(), bearer(&corev1.CheckSuppressionRequest{
		Email: "reader@example.org", Stream: corev1.Stream_STREAM_TRANSACTIONAL,
	}))
	require.NoError(t, err)
	assert.False(t, tx.Msg.GetSuppressed(), "the marketing unsubscribe leaves transactional mail alone")

	forged := token[:len(token)-2] + map[bool]string{true: "AA", false: "BB"}[!strings.HasSuffix(token, "AA")]
	assert.Equal(t, http.StatusNotFound, call(http.MethodPost, "unsub.localhost", "/u/"+forged, "List-Unsubscribe=One-Click").Code)

	response = call(http.MethodGet, "mta-sts.acme.test", "/.well-known/mta-sts.txt", "")
	require.Equal(t, http.StatusOK, response.Code)
	assert.True(t, strings.HasPrefix(response.Body.String(), "version: STSv1\r\nmode: testing\r\n"), response.Body.String())
	assert.Equal(t, http.StatusNotFound, call(http.MethodGet, "mta-sts.other.test", "/.well-known/mta-sts.txt", "").Code)
}

// TestEdgeRejectsOtherTokens: EdgeService accepts only the edge token, and
// the edge token opens no other service.
func TestEdgeRejectsOtherTokens(t *testing.T) {
	t.Parallel()
	cfg := edgeConfig()
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	edge, err := httpapi.NewEdge(httpapi.EdgeOptions{
		CoreURL: srv.URL, Token: "not-the-edge-token-0123456789abcdef", HTTPClient: srv.Client(),
		Logger: logging.New(io.Discard, logging.Options{}),
	})
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/.well-known/mta-sts.txt", http.NoBody)
	r.Host = "mta-sts.acme.test"
	w := httptest.NewRecorder()
	edge.ServeHTTP(w, r)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "a wrong token is an outage, not a 404 an attacker could probe")

	creds := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	req := bearer(&corev1.AuthenticateRequest{})
	req.Header().Set("Authorization", "Bearer "+testEdgeToken)
	_, err = creds.Authenticate(t.Context(), req)
	require.Error(t, err)
	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)
	mreq := bearer(&corev1.GetMessageRequest{MessageId: "msg_x"})
	mreq.Header().Set("Authorization", "Bearer "+testEdgeToken)
	_, err = msgs.GetMessage(t.Context(), mreq)
	require.Error(t, err, "the edge token opens no tenant API")
}

func TestEdgeConfigValidation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mod  func(*app.Config)
		want string
	}{
		"short edge token":   {func(c *app.Config) { c.EdgeToken = "short" }, "CONCORD_EDGE_TOKEN"},
		"shared edge token":  {func(c *app.Config) { c.WorkerToken = c.EdgeToken }, "CONCORD_EDGE_TOKEN"},
		"secrets only":       {func(c *app.Config) { c.UnsubscribeBaseURL = "" }, "CONCORD_UNSUBSCRIBE_BASE_URL"},
		"base only":          {func(c *app.Config) { c.UnsubscribeSecrets = "" }, "CONCORD_UNSUBSCRIBE_SECRETS"},
		"short secret":       {func(c *app.Config) { c.UnsubscribeSecrets = "short" }, "CONCORD_UNSUBSCRIBE_SECRETS"},
		"base with path":     {func(c *app.Config) { c.UnsubscribeBaseURL = "https://unsub.example.com/x" }, "CONCORD_UNSUBSCRIBE_BASE_URL"},
		"negative enforce":   {func(c *app.Config) { c.MTASTSEnforceAfter = -1 }, "CONCORD_MTA_STS_ENFORCE_AFTER"},
		"bad mx host":        {func(c *app.Config) { c.DNSMXHosts = "mx1.example.com,not a host" }, "CONCORD_DNS_MX_HOSTS"},
		"single label mx":    {func(c *app.Config) { c.DNSMXHosts = "localhost" }, "CONCORD_DNS_MX_HOSTS"},
		"bad imap host":      {func(c *app.Config) { c.DNSIMAPHost = "not a host" }, "CONCORD_DNS_IMAP_HOST"},
		"single label smtp":  {func(c *app.Config) { c.DNSSubmissionHost = "localhost" }, "CONCORD_DNS_SMTP_HOST"},
		"prod http base url": {func(c *app.Config) { c.Env = "prod" }, "CONCORD_UNSUBSCRIBE_BASE_URL"},
	} {
		cfg := edgeConfig()
		cfg.TransportDriver = "smtp"
		tc.mod(&cfg)
		err := cfg.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.NotContains(t, err.Error(), testUnsubSecret, name)
		assert.NotContains(t, err.Error(), testEdgeToken, name)
	}
	cfg := edgeConfig()
	cfg.TransportDriver = "smtp"
	cfg.DNSMXHosts = "mx1.example.com, mx2.example.com."
	cfg.DNSIMAPHost, cfg.DNSPOP3Host, cfg.DNSSubmissionHost, cfg.DNSAutoconfigHost = "imap.example.com", "pop.example.com.", " smtp.example.com", "autoconfig.example.com"
	require.NoError(t, cfg.Validate())
}
