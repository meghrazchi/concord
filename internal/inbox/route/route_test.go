package route_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/route"
	"github.com/meghrazchi/concord/internal/platform/netguard"
	"github.com/meghrazchi/concord/pkg/webhook"
)

func TestPostSigned(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	secret := []byte("whsec_test-secret-value-of-sufficient-length")
	var got struct {
		body []byte
		sig  string
		id   string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.body, _ = io.ReadAll(r.Body)
		got.sig, got.id = r.Header.Get(webhook.SignatureHeader), r.Header.Get(webhook.EventIDHeader)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	p := route.New(route.Config{Policy: netguard.Policy{AllowPrivate: true}, AllowHTTP: true, Now: func() time.Time { return now }})
	require.NoError(t, p.Post(t.Context(), srv.URL, secret, "evt_1", []byte(`{"a":1}`)))
	assert.Equal(t, `{"a":1}`, string(got.body))
	assert.Equal(t, "evt_1", got.id)
	require.NoError(t, webhook.Verify(secret, got.sig, got.body, now, time.Minute))
	assert.Equal(t, route.OutcomeDelivered, route.OutcomeOf(nil))
}

func TestPostFailures(t *testing.T) {
	t.Parallel()
	dev := route.Config{Policy: netguard.Policy{AllowPrivate: true}, AllowHTTP: true}
	status := func(code int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://169.254.169.254/")
			w.WriteHeader(code)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	cases := map[string]struct {
		cfg     route.Config
		url     string
		outcome string
		status  int
	}{
		"5xx":             {cfg: dev, url: status(500).URL, outcome: route.OutcomeRejected, status: 500},
		"redirect":        {cfg: dev, url: status(302).URL, outcome: route.OutcomeRejected, status: 302},
		"loopback (prod)": {cfg: route.Config{AllowHTTP: true}, url: status(200).URL, outcome: route.OutcomeBlocked},
		"metadata":        {cfg: route.Config{AllowHTTP: true}, url: "http://169.254.169.254/latest/meta-data", outcome: route.OutcomeBlocked},
		"loopback https":  {cfg: route.Config{}, url: "https://127.0.0.1:1/", outcome: route.OutcomeBlocked},
		"http in prod":    {cfg: route.Config{}, url: "http://example.com/", outcome: route.OutcomeBlocked},
		"userinfo":        {cfg: dev, url: "https://u:p@example.com/", outcome: route.OutcomeBlocked},
		"garbage":         {cfg: dev, url: "::not a url", outcome: route.OutcomeBlocked},
		"refused":         {cfg: dev, url: "http://127.0.0.1:1/", outcome: route.OutcomeFailed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := route.New(tc.cfg).Post(t.Context(), tc.url, []byte("s"), "evt", []byte("{}"))
			require.Error(t, err)
			var re *route.Error
			require.ErrorAs(t, err, &re)
			assert.Equal(t, tc.outcome, re.Outcome)
			assert.Equal(t, tc.status, re.Status)
			assert.Equal(t, tc.outcome, route.OutcomeOf(err))
			assert.NotContains(t, err.Error(), "169.254")
			assert.NotContains(t, err.Error(), "example.com")
		})
	}
	assert.Equal(t, route.OutcomeFailed, route.OutcomeOf(errors.New("x")))
}
