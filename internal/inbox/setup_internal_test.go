package inbox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// fakeSync answers ListInboundDomains when the bearer token matches.
type fakeSync struct {
	corev1connect.UnimplementedInboxSyncServiceHandler
	token string
}

func (f *fakeSync) ListInboundDomains(_ context.Context, req *connect.Request[corev1.ListInboundDomainsRequest]) (
	*connect.Response[corev1.ListInboundDomainsResponse], error,
) {
	if tok, err := authn.BearerToken(req.Header()); err != nil || tok != f.token {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("unauthenticated"))
	}
	return connect.NewResponse(&corev1.ListInboundDomainsResponse{}), nil
}

func newSyncServer(t *testing.T, token string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewInboxSyncServiceHandler(&fakeSync{token: token}))
	srv := httptest.NewUnstartedServer(mux)
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &p
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestCoreReady(t *testing.T) {
	t.Parallel()
	token := strings.Repeat("t", 40)
	url := newSyncServer(t, token)
	good := NewClients(&Config{CoreURL: url, InboxToken: token})
	require.NoError(t, coreReady(good.Sync, "default")(t.Context()))

	bad := NewClients(&Config{CoreURL: url, InboxToken: strings.Repeat("x", 40)})
	err := coreReady(bad.Sync, "default")(t.Context())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "xxxx", "the token is never in the error")
}

func TestStartLoopStopsOnShutdown(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	stop := startLoop(context.Background(), func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	})
	<-started
	require.NoError(t, stop(t.Context()))
}

func TestStartLoopReportsAStuckLoop(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	stop := startLoop(context.Background(), func(context.Context) { <-release })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond) // timing: only waits
	defer cancel()
	require.ErrorIs(t, stop(ctx), context.DeadlineExceeded)
	close(release)
}

func TestAttachmentsDriver(t *testing.T) {
	t.Parallel()
	s, err := attachments(t.Context(), &Config{Attachments: attach.DriverNone})
	require.NoError(t, err)
	assert.IsType(t, attach.None{}, s)

	s, err = attachments(t.Context(), &Config{
		Attachments: attach.DriverS3, S3Bucket: "inbound", S3Region: "us-east-1",
		S3Endpoint: "http://seaweedfs:8333", S3PathStyle: true,
	})
	require.NoError(t, err)
	assert.NotNil(t, s)
}

func TestNewCoreHTTPClientProtocols(t *testing.T) {
	t.Parallel()
	h2c := NewCoreHTTPClient("http://core:8080").Transport.(*http.Transport)
	assert.True(t, h2c.Protocols.UnencryptedHTTP2())
	tls := NewCoreHTTPClient("https://core").Transport.(*http.Transport)
	assert.True(t, tls.Protocols.HTTP2())
}
