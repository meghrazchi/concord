package workloadid_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/workloadid"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// stubVerifier maps raw tokens to results.
type stubVerifier map[string]verifyResult

type verifyResult struct {
	identity workloadid.Identity
	err      error
}

func (s stubVerifier) Verify(_ context.Context, rawToken string) (workloadid.Identity, error) {
	result, ok := s[rawToken]
	if !ok {
		return workloadid.Identity{}, workloadid.ErrInvalidToken
	}
	return result.identity, result.err
}

// logBuffer is a goroutine-safe log sink.
type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// coreServer serves UsageService (a tenant unary RPC allowed for concord-api
// and concord-mcp) and MailScanService (a client-streaming RPC allowed for
// concord-operator) behind the interceptor. The unimplemented handlers answer
// UNIMPLEMENTED, which is how the tests see that a call passed the check.
type coreServer struct {
	*httptest.Server
	reader sdkmetric.Reader
	logs   *logBuffer
}

func newCoreServer(t *testing.T, verifier workloadid.TokenVerifier) *coreServer {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	logs := &logBuffer{}
	interceptor, err := workloadid.NewInterceptor(workloadid.InterceptorConfig{
		Verifier: verifier, TrustDomain: testDomain, Namespace: testNamespace,
		Meter: provider.Meter("test"), Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewUsageServiceHandler(corev1connect.UnimplementedUsageServiceHandler{}, connect.WithInterceptors(interceptor)))
	mux.Handle(corev1connect.NewMailScanServiceHandler(corev1connect.UnimplementedMailScanServiceHandler{}, connect.WithInterceptors(interceptor)))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &coreServer{Server: server, reader: reader, logs: logs}
}

func (s *coreServer) getUsage(token string) error {
	client := corev1connect.NewUsageServiceClient(s.Client(), s.URL)
	request := connect.NewRequest(&corev1.GetUsageRequest{})
	if token != "" {
		request.Header().Set(workload.HeaderName, token)
	}
	_, err := client.GetUsage(context.Background(), request)
	return err
}

func (s *coreServer) scanMessage(token string) error {
	client := corev1connect.NewMailScanServiceClient(s.Client(), s.URL)
	stream := client.ScanMessage(context.Background())
	if token != "" {
		stream.RequestHeader().Set(workload.HeaderName, token)
	}
	_ = stream.Send(&corev1.ScanMessageRequest{})
	_, err := stream.CloseAndReceive()
	return err
}

// refusals returns the refusal counter as "procedure|caller|reason" -> count.
func (s *coreServer) refusals(t *testing.T) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, s.reader.Collect(context.Background(), &collected))
	out := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "concord_workload_refusals_total" {
				continue
			}
			for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
				procedure, _ := point.Attributes.Value("procedure")
				caller, _ := point.Attributes.Value("caller")
				why, _ := point.Attributes.Value("reason")
				out[procedure.AsString()+"|"+caller.AsString()+"|"+why.AsString()] += point.Value
			}
		}
	}
	return out
}

func identityOf(serviceAccount string) workloadid.Identity {
	return workloadid.Identity{Namespace: testNamespace, ServiceAccount: serviceAccount}
}

const (
	usageProcedure = corev1connect.UsageServiceGetUsageProcedure
	scanProcedure  = corev1connect.MailScanServiceScanMessageProcedure
)

func TestInterceptorUnaryDecisions(t *testing.T) {
	t.Parallel()
	verifier := stubVerifier{
		"api-token":      {identity: identityOf("concord-api")},
		"mcp-token":      {identity: identityOf("concord-mcp")},
		"worker-token":   {identity: identityOf("concord-worker")},
		"stranger-token": {identity: identityOf("some-other-app")},
		"foreign-ns":     {identity: workloadid.Identity{Namespace: "other", ServiceAccount: "concord-api"}},
		"outage-token":   {err: workloadid.ErrKeysUnavailable},
	}
	tests := []struct {
		name        string
		token       string
		wantCode    connect.Code
		wantRefusal string // "caller|reason", empty when the call passes
	}{
		{name: "allowed workload", token: "api-token", wantCode: connect.CodeUnimplemented},
		{name: "another allowed workload", token: "mcp-token", wantCode: connect.CodeUnimplemented},
		{name: "known workload the procedure does not list", token: "worker-token", wantCode: connect.CodePermissionDenied, wantRefusal: "concord-worker|not_allowed"},
		{name: "unknown service account", token: "stranger-token", wantCode: connect.CodePermissionDenied, wantRefusal: "other|not_allowed"},
		{name: "listed name in another namespace", token: "foreign-ns", wantCode: connect.CodePermissionDenied, wantRefusal: "other|not_allowed"},
		{name: "no token", token: "", wantCode: connect.CodeUnauthenticated, wantRefusal: "unknown|missing_token"},
		{name: "invalid token", token: "forged", wantCode: connect.CodeUnauthenticated, wantRefusal: "unknown|invalid_token"},
		{name: "keys unavailable", token: "outage-token", wantCode: connect.CodeUnavailable, wantRefusal: "unknown|keys_unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := newCoreServer(t, verifier)

			err := server.getUsage(tt.token)

			require.Error(t, err)
			assert.Equal(t, tt.wantCode, connect.CodeOf(err))
			want := map[string]int64{}
			if tt.wantRefusal != "" {
				want[usageProcedure+"|"+tt.wantRefusal] = 1
			}
			assert.Equal(t, want, server.refusals(t))
		})
	}
}

func TestInterceptorStreamingDecisions(t *testing.T) {
	t.Parallel()
	verifier := stubVerifier{
		"operator-token": {identity: identityOf("concord-operator")},
		"smtp-token":     {identity: identityOf("concord-smtp")},
	}
	tests := []struct {
		name     string
		token    string
		wantCode connect.Code
	}{
		{name: "allowed workload", token: "operator-token", wantCode: connect.CodeUnimplemented},
		{name: "workload not listed", token: "smtp-token", wantCode: connect.CodePermissionDenied},
		{name: "no token", token: "", wantCode: connect.CodeUnauthenticated},
		{name: "invalid token", token: "forged", wantCode: connect.CodeUnauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := newCoreServer(t, verifier)

			err := server.scanMessage(tt.token)

			assert.Equal(t, tt.wantCode, connect.CodeOf(err))
		})
	}
}

func TestInterceptorRefusalsCarryReasonCodes(t *testing.T) {
	t.Parallel()
	server := newCoreServer(t, stubVerifier{"worker-token": {identity: identityOf("concord-worker")}})

	denied := server.getUsage("worker-token")
	missing := server.getUsage("")

	deniedReason, _, _ := reason.FromError(denied)
	missingReason, _, _ := reason.FromError(missing)
	assert.Equal(t, reason.UnauthorizedScope, deniedReason)
	assert.Equal(t, reason.Unauthenticated, missingReason)
}

func TestInterceptorLogsTheSPIFFEIDAndNeverTheToken(t *testing.T) {
	t.Parallel()
	const secret = "super-secret-token-value"
	server := newCoreServer(t, stubVerifier{secret: {identity: identityOf("concord-worker")}})

	require.Error(t, server.getUsage(secret))

	logs := server.logs.String()
	assert.Contains(t, logs, "spiffe://cluster.local/ns/concord/sa/concord-worker")
	assert.Contains(t, logs, usageProcedure)
	assert.NotContains(t, logs, secret)
	for key := range server.refusals(t) {
		assert.NotContains(t, key, secret, "metric labels never hold token contents")
	}
}

func TestInterceptorEndToEndWithTheClustersKeys(t *testing.T) {
	t.Parallel()
	signingKey := newRSASigner(t, "key-1")
	verifier := newVerifier(t, newFakeCluster(t, signingKey))
	server := newCoreServer(t, verifier)
	// A token dated at testNow is valid for the verifier's clock.
	allowed := signingKey.token(t, tokenSpec{serviceAccount: "concord-api"})
	forbidden := signingKey.token(t, tokenSpec{serviceAccount: "concord-smtp"})
	expired := signingKey.token(t, tokenSpec{serviceAccount: "concord-api", expiresIn: -time.Hour})

	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(server.getUsage(allowed)))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(server.getUsage(forbidden)))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(server.getUsage(expired)))
}

func TestInterceptorClientCallsPassThrough(t *testing.T) {
	t.Parallel()
	interceptor, err := workloadid.NewInterceptor(workloadid.InterceptorConfig{
		Verifier: stubVerifier{}, TrustDomain: testDomain, Namespace: testNamespace, Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	backend := httptest.NewServer(corev1connectUsageUnimplemented())
	t.Cleanup(backend.Close)
	client := corev1connect.NewUsageServiceClient(backend.Client(), backend.URL, connect.WithInterceptors(interceptor))

	_, err = client.GetUsage(context.Background(), connect.NewRequest(&corev1.GetUsageRequest{}))

	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "the interceptor does not check outgoing calls")
}

func corev1connectUsageUnimplemented() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewUsageServiceHandler(corev1connect.UnimplementedUsageServiceHandler{}))
	return mux
}

func TestNewInterceptorRequiresItsParts(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.DiscardHandler)
	tests := []struct {
		name string
		cfg  workloadid.InterceptorConfig
	}{
		{name: "no verifier", cfg: workloadid.InterceptorConfig{TrustDomain: testDomain, Namespace: testNamespace, Logger: logger}},
		{name: "no trust domain", cfg: workloadid.InterceptorConfig{Verifier: stubVerifier{}, Namespace: testNamespace, Logger: logger}},
		{name: "no namespace", cfg: workloadid.InterceptorConfig{Verifier: stubVerifier{}, TrustDomain: testDomain, Logger: logger}},
		{name: "no logger", cfg: workloadid.InterceptorConfig{Verifier: stubVerifier{}, TrustDomain: testDomain, Namespace: testNamespace}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := workloadid.NewInterceptor(tt.cfg)

			assert.Error(t, err)
		})
	}
}
