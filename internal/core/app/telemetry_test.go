package app_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// TestMainMeasuresRequests: the core exports the HTTP server metrics the
// canary analysis reads and the RPC server metrics, by procedure and
// Connect code, with second-scale (millisecond) buckets.
func TestMainMeasuresRequests(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan [2]net.Addr, 1)
	code := make(chan int, 1)
	go func() {
		code <- app.Main(ctx, app.Options{Program: service.Program{
			Environ: baseEnv(), Stdout: io.Discard,
			OnListening: func(p, a net.Addr) { addrs <- [2]net.Addr{p, a} },
		}})
	}()
	a := <-addrs
	client := corev1connect.NewUsageServiceClient(http.DefaultClient, "http://"+a[0].String())
	_, err := client.GetUsage(t.Context(), connect.NewRequest(&corev1.GetUsageRequest{}))
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+a[1].String()+"/metrics", http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	metrics := string(body)
	assert.Regexp(t, `http_server_request_duration_seconds_count\{[^}]*http_response_status_code="401",`+
		`http_route="/concord.core.v1.UsageService/"[^}]*\} 1`, metrics)
	assert.Regexp(t, `rpc_server_call_duration_seconds_count\{[^}]*rpc_method="concord.core.v1.UsageService/GetUsage",`+
		`rpc_response_status_code="UNAUTHENTICATED"[^}]*\} 1`, metrics)
	assert.Regexp(t, `rpc_server_call_duration_seconds_bucket\{[^}]*le="0.035"`, metrics, "the send latency SLO (35 ms) has a bucket")
	assert.NotContains(t, metrics, "peer_address")
	cancel()
	assert.Equal(t, service.ExitOK, <-code)
}
