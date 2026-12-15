package scheduler

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// Core is the part of SchedulerService the scheduler calls
// (corev1connect.SchedulerServiceClient).
type Core = corev1connect.SchedulerServiceClient

// NewCoreHTTPClient returns the HTTP client for Mail Core calls: HTTP/2 with
// prior knowledge (h2c) for http:// URLs, negotiated for https://. Deadlines
// come from contexts.
func NewCoreHTTPClient(coreURL string) *http.Client {
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        10,
	}
	var protocols http.Protocols
	if strings.HasPrefix(coreURL, "http://") {
		protocols.SetUnencryptedHTTP2(true)
	} else {
		protocols.SetHTTP1(true)
		protocols.SetHTTP2(true)
	}
	transport.Protocols = &protocols
	return &http.Client{Transport: transport}
}

// bearer returns a client interceptor that presents the service token.
func bearer(token string) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if req.Spec().IsClient {
				authn.SetBearerToken(req.Header(), token)
			}
			return next(ctx, req)
		}
	}
}

// NewCoreClient returns the SchedulerService client authenticated with the
// service token and the workload identity.
func NewCoreClient(cfg *Config, opts ...connect.ClientOption) Core {
	opts = append(opts, connect.WithInterceptors(bearer(cfg.SchedulerToken)))
	return corev1connect.NewSchedulerServiceClient(workload.Wrap(NewCoreHTTPClient(cfg.CoreURL), cfg.WorkloadTokenFile), cfg.CoreURL, opts...)
}
