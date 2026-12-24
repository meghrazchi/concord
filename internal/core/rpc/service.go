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
	"github.com/meghrazchi/concord/internal/platform/clientip"
)

// ServicePrincipal is an authenticated platform service (concord-worker),
// as opposed to a tenant's credential. It carries no organization: service
// RPCs derive the tenant from signed data (for example a VERP token).
type ServicePrincipal struct {
	// Name identifies the service ("concord-worker").
	Name string
}

// ServiceAuthenticator resolves the bearer token of a platform service.
// The minimal implementation is a shared secret (NewServiceToken); a
// workload-identity implementation (SPIFFE/mTLS) can replace it without
// changing the service handlers.
type ServiceAuthenticator interface {
	// AuthenticateService returns the service a token belongs to. Errors:
	// model.ErrUnauthenticated for any unknown token.
	AuthenticateService(ctx context.Context, token string) (ServicePrincipal, error)
}

// ServiceToken is a ServiceAuthenticator over one shared secret
// (CONCORD_WORKER_TOKEN), compared in constant time. Service tokens are not
// tenant keys: they authenticate only the service-only RPCs
// (DeliveryService, DeliveryEventService), and tenant keys never
// authenticate there (docs/THREAT_MODEL.md T26).
type ServiceToken struct {
	name string
	hash [sha256.Size]byte
}

var _ ServiceAuthenticator = (*ServiceToken)(nil)

// MinServiceTokenBytes is the minimum length of a service token.
const MinServiceTokenBytes = 32

// NewServiceToken returns an authenticator that accepts token as the
// service name. Errors: model.ErrInvalid for an empty name or a token
// shorter than MinServiceTokenBytes (an empty token never authenticates
// anything).
func NewServiceToken(name, token string) (*ServiceToken, error) {
	if name == "" {
		return nil, model.Invalid("service_name", "is required")
	}
	if len(token) < MinServiceTokenBytes {
		return nil, model.Invalid("service_token", "must be at least 32 bytes")
	}
	return &ServiceToken{name: name, hash: sha256.Sum256([]byte(token))}, nil
}

// AuthenticateService implements ServiceAuthenticator. Hashing both sides
// first makes the comparison constant time regardless of length.
func (s *ServiceToken) AuthenticateService(_ context.Context, token string) (ServicePrincipal, error) {
	got := sha256.Sum256([]byte(token))
	if token == "" || subtle.ConstantTimeCompare(got[:], s.hash[:]) != 1 {
		return ServicePrincipal{}, model.ErrUnauthenticated
	}
	return ServicePrincipal{Name: s.name}, nil
}

type servicePrincipalKey struct{}

// WithServicePrincipal returns a context carrying p.
func WithServicePrincipal(ctx context.Context, p ServicePrincipal) context.Context {
	return context.WithValue(ctx, servicePrincipalKey{}, p)
}

// RequireServicePrincipal returns the service principal of ctx. Errors:
// model.ErrUnauthenticated when the caller is not an authenticated service
// (a tenant principal never is).
func RequireServicePrincipal(ctx context.Context) (ServicePrincipal, error) {
	p, ok := ctx.Value(servicePrincipalKey{}).(ServicePrincipal)
	if !ok || p.Name == "" {
		return ServicePrincipal{}, model.ErrUnauthenticated
	}
	return p, nil
}

// serviceInterceptor authenticates service RPCs with a ServiceAuthenticator.
type serviceInterceptor struct {
	auth ServiceAuthenticator
}

var _ connect.Interceptor = serviceInterceptor{}

func (s serviceInterceptor) authenticate(ctx context.Context, h http.Header) (context.Context, error) {
	token, err := authn.BearerToken(h)
	if err != nil {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	p, err := s.auth.AuthenticateService(ctx, token)
	if err != nil {
		if errors.Is(err, model.ErrUnauthenticated) {
			return nil, ToConnect(model.ErrUnauthenticated)
		}
		return nil, ToConnect(err)
	}
	return WithServicePrincipal(ctx, p), nil
}

// WrapUnary implements connect.Interceptor.
func (s serviceInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		ctx, err := s.authenticate(clientip.With(ctx, req.Header().Get(clientip.Header)), req.Header())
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
		ctx, err := s.authenticate(clientip.With(ctx, conn.RequestHeader().Get(clientip.Header)), conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
