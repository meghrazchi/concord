package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
)

func metricsOf(t *testing.T, p *telemetry.Provider) string {
	t.Helper()
	rec := httptest.NewRecorder()
	p.MetricsHandler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	b, err := io.ReadAll(rec.Body)
	require.NoError(t, err)
	var out []string
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "http_server_request_duration_seconds_count") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func instrumented(t *testing.T) *telemetry.Provider {
	t.Helper()
	p, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: "concord-api"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Shutdown(context.WithoutCancel(t.Context())) })
	return p
}

// TestServerMetricsCarryRouteTemplates: the API's mux sits below
// middleware that copies the request; the route still reaches the HTTP
// server metrics, as the template and never the raw path.
func TestServerMetricsCarryRouteTemplates(t *testing.T) {
	t.Parallel()
	provider := instrumented(t)
	api, err := httpapi.New(httpapi.Options{CoreURL: "http://127.0.0.1:1", Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	h := provider.HTTPHandler(api, telemetry.HTTPOptions{})
	for _, target := range []string{"/v1/messages/msg_secret_1", "/v1/suppressions/ana%40example.org", "/v1/nothing/here"} {
		method := http.MethodGet
		if strings.HasPrefix(target, "/v1/suppressions/") {
			method = http.MethodDelete
		}
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody))
	}
	got := metricsOf(t, provider)
	assert.Contains(t, got, `http_route="/v1/messages/{id}"`)
	assert.Contains(t, got, `http_route="/v1/suppressions/{email}"`)
	assert.Contains(t, got, `http_response_status_code="404"`)
	for _, leak := range []string{"msg_secret_1", "ana", "example.org", "/v1/nothing"} {
		assert.NotContains(t, got, leak)
	}
}

func TestEdgeServerMetricsCarryRouteTemplates(t *testing.T) {
	t.Parallel()
	p := instrumented(t)
	e := newEdgeEnv(t, nil)
	h := p.HTTPHandler(e.edge, telemetry.HTTPOptions{})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/.well-known/mta-sts.txt", http.NoBody)
	r.Host = "mta-sts.acme.test"
	h.ServeHTTP(httptest.NewRecorder(), r)
	got := metricsOf(t, p)
	assert.Contains(t, got, `http_route="/.well-known/mta-sts.txt"`)
	assert.NotContains(t, got, "acme.test", "the tenant's host is never a label")
}
