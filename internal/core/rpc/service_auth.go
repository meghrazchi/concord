package rpc

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// MinServiceTokenBytes is the shortest accepted service token.
const MinServiceTokenBytes = 32

// ServiceAuthenticator verifies the shared service token of a platform
// service (concord-worker) in constant time. Service tokens are not tenant
// keys: they authenticate only the worker-only services (DeliveryService),
// and tenant keys never authenticate there (docs/THREAT_MODEL.md T14).
type ServiceAuthenticator struct {
	name string
	sum  [sha256.Size]byte
}

// NewServiceAuthenticator returns an authenticator for the service called
// name whose token is token. Errors: a token shorter than
// MinServiceTokenBytes.
func NewServiceAuthenticator(name, token string) (*ServiceAuthenticator, error) {
	if len(token) < MinServiceTokenBytes || name == "" {
		return nil, errors.New("rpc: a service name and a token of at least 32 bytes are required")
	}
	return &ServiceAuthenticator{name: name, sum: sha256.Sum256([]byte(token))}, nil
}

// Verify reports whether presented is the token. Both sides are hashed first
// so the comparison takes the same time whatever the presented length.
func (a *ServiceAuthenticator) Verify(presented string) bool {
	got := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(got[:], a.sum[:]) == 1
}

type serviceKey struct{}

// WithService returns a context carrying the authenticated service name.
func WithService(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, serviceKey{}, name)
}

// RequireService returns model.ErrPermissionDenied unless ctx carries the
// service principal name (set by the service interceptor only).
func RequireService(ctx context.Context, name string) error {
	if got, ok := ctx.Value(serviceKey{}).(string); !ok || got != name {
		return model.ErrPermissionDenied
	}
	return nil
}

// serviceInterceptor authenticates worker-only RPCs with the service token.
type serviceInterceptor struct {
	auth *ServiceAuthenticator
}

var _ connect.Interceptor = serviceInterceptor{}

func (s serviceInterceptor) authenticate(ctx context.Context, h http.Header) (context.Context, error) {
	token, err := authn.BearerToken(h)
	if err != nil || !s.auth.Verify(token) {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	return WithService(ctx, s.auth.name), nil
}

// WrapUnary implements connect.Interceptor.
func (s serviceInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		ctx, err := s.authenticate(ctx, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

// WrapStreamingClient implements connect.Interceptor (no-op).
func (serviceInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

// WrapStreamingHandler implements connect.Interceptor.
func (s serviceInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := s.authenticate(ctx, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
