package app_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

const (
	testTrackingSecret = "test-tracking-secret-aaaaaaaaaaaaaaaaaaaaaaaa"
	testTrackingHost   = "track.concord.test"
)

func trackingConfig() app.Config {
	cfg := edgeConfig()
	cfg.TrackingSecrets = testTrackingSecret
	cfg.DNSTrackingHost = testTrackingHost
	return cfg
}

func TestTrackingConfigValidation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mod  func(*app.Config)
		want string
	}{
		"secrets without host": {func(c *app.Config) { c.DNSTrackingHost = "" }, "CONCORD_DNS_TRACKING_HOST"},
		"host without secrets": {func(c *app.Config) { c.TrackingSecrets = "" }, "CONCORD_TRACKING_SECRETS"},
		"short secret":         {func(c *app.Config) { c.TrackingSecrets = "short" }, "CONCORD_TRACKING_SECRETS"},
		"bad host":             {func(c *app.Config) { c.DNSTrackingHost = "not a host" }, "CONCORD_DNS_TRACKING_HOST"},
		"single label host":    {func(c *app.Config) { c.DNSTrackingHost = "localhost" }, "CONCORD_DNS_TRACKING_HOST"},
		"negative ttl":         {func(c *app.Config) { c.TrackingTokenTTL = -time.Hour }, "CONCORD_TRACKING_TOKEN_TTL"},
	} {
		cfg := trackingConfig()
		cfg.TransportDriver = "smtp"
		tc.mod(&cfg)
		err := cfg.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.NotContains(t, err.Error(), testTrackingSecret, name)
	}
	cfg := trackingConfig()
	cfg.TransportDriver = "smtp"
	cfg.TrackingTokenTTL = 24 * time.Hour
	cfg.DNSTrackingHost = "Track.Concord.Test."
	require.NoError(t, cfg.Validate())
	plain := edgeConfig()
	plain.TransportDriver = "smtp"
	require.NoError(t, plain.Validate(), "tracking is off by default")
}

// TestTrackingEndToEnd follows a click and an open token through the edge
// role into the core: the redirect is the destination sealed in the token,
// the events are recorded once tracking is on for the domain, and nothing is
// recorded while it is off.
func TestTrackingEndToEnd(t *testing.T) {
	t.Parallel()
	cfg := trackingConfig()
	drivers, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, drivers.Close(context.Background())) })
	core, err := app.Wire(cfg, drivers, logging.New(io.Discard, logging.Options{}))
	require.NoError(t, err)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	auth, err := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL).Authenticate(t.Context(), bearer(&corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	orgID := model.OrgID(auth.Msg.GetPrincipal().GetOrgId())
	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)
	sent, err := msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "News <news@acme.test>", To: []string{"reader@example.org"}, Stream: corev1.Stream_STREAM_MARKETING,
		Subject: "Monthly news", Html: "<p><a href=\"https://acme.test/pricing\">Pricing</a></p>", IdempotencyKey: "tracking-e2e-1",
	}))
	require.NoError(t, err)

	codec, err := tracking.ParseSecrets(testTrackingSecret)
	require.NoError(t, err)
	seal := func(kind tracking.Kind, url string) string {
		token, encodeErr := codec.Encode(tracking.Token{
			Kind: kind, OrgID: orgID, MessageID: model.MessageID(sent.Msg.GetMessageId()),
			ExpiresAt: time.Now().Add(time.Hour), URL: url,
		})
		require.NoError(t, encodeErr)
		return token
	}
	edge, err := httpapi.NewEdge(httpapi.EdgeOptions{
		CoreURL: srv.URL, Token: testEdgeToken, UnsubscribeHost: "unsub.localhost", HTTPClient: srv.Client(),
		Logger: logging.New(io.Discard, logging.Options{}),
	})
	require.NoError(t, err)
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		r.Host = "links.acme.test"
		r.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh) AppleWebKit/605.1.15 Version/17.0 Safari/605.1.15")
		w := httptest.NewRecorder()
		edge.ServeHTTP(w, r)
		return w
	}
	trackingEvents := func() (opened, clicked int) {
		res, listErr := msgs.ListMessageEvents(t.Context(), bearer(&corev1.ListMessageEventsRequest{MessageId: sent.Msg.GetMessageId()}))
		require.NoError(t, listErr)
		for _, e := range res.Msg.GetEvents() {
			if e.GetType() == corev1.EventType_EVENT_TYPE_OPENED {
				opened++
			}
			if e.GetType() == corev1.EventType_EVENT_TYPE_CLICKED {
				clicked++
				assert.Equal(t, "class=human link=0", e.GetDetail(), "the class and position, never the URL")
			}
		}
		return opened, clicked
	}
	clickPath := "/c/" + seal(tracking.KindClick, "https://acme.test/pricing")
	openPath := "/o/" + seal(tracking.KindOpen, "")

	// Tracking is off for the domain: the link still works, nothing is recorded.
	response := get(clickPath)
	require.Equal(t, http.StatusFound, response.Code)
	assert.Equal(t, "https://acme.test/pricing", response.Header().Get("Location"))
	require.Equal(t, http.StatusOK, get(openPath).Code)
	opened, clicked := trackingEvents()
	assert.Zero(t, opened+clicked, "tracking is opt-in")

	domain, err := drivers.Stores.Domains.GetDomainByName(t.Context(), orgID, "acme.test")
	require.NoError(t, err)
	_, err = drivers.Stores.Domains.SetTrackingCertificateReady(t.Context(), orgID, domain.ID, true)
	require.NoError(t, err)
	_, err = drivers.Stores.Domains.SetTrackingEnabled(t.Context(), orgID, domain.ID, true)
	require.NoError(t, err)

	response = get(clickPath)
	require.Equal(t, http.StatusFound, response.Code)
	assert.Equal(t, "https://acme.test/pricing", response.Header().Get("Location"))
	require.Equal(t, http.StatusOK, get(openPath).Code)
	opened, clicked = trackingEvents()
	assert.Equal(t, 1, opened)
	assert.Equal(t, 1, clicked)

	forged := clickPath[:len(clickPath)-2] + map[bool]string{true: "AA", false: "BB"}[clickPath[len(clickPath)-2:] != "AA"]
	response = get(forged)
	assert.Equal(t, http.StatusNotFound, response.Code, "a forged token never redirects")
	assert.Empty(t, response.Header().Get("Location"))
}
