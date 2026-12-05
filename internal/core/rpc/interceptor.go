package rpc

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// authInterceptor authenticates every incoming RPC: the bearer key from the
// Authorization header is resolved by the Authenticator into a principal
// that is stored in the context (WithPrincipal). Requests without a valid
// key never reach a handler.
type authInterceptor struct {
	auth Authenticator
}

var _ connect.Interceptor = authInterceptor{}

// NewAuthInterceptor returns the authentication interceptor for unary and
// streaming handlers. Client-side calls pass through unchanged.
func NewAuthInterceptor(auth Authenticator) connect.Interceptor {
	return authInterceptor{auth: auth}
}

func (a authInterceptor) authenticate(ctx context.Context, h http.Header) (context.Context, error) {
	token, err := authn.BearerToken(h)
	if err != nil {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	p, err := a.auth.Authenticate(ctx, token)
	if err != nil {
		if errors.Is(err, model.ErrUnauthenticated) {
			return nil, ToConnect(model.ErrUnauthenticated)
		}
		return nil, ToConnect(err)
	}
	if p.OrgID == "" {
		return nil, ToConnect(model.ErrUnauthenticated)
	}
	return WithPrincipal(ctx, p), nil
}

// WrapUnary implements connect.Interceptor.
func (a authInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		ctx, err := a.authenticate(ctx, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

// WrapStreamingClient implements connect.Interceptor (no-op).
func (authInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

// WrapStreamingHandler implements connect.Interceptor.
func (a authInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := a.authenticate(ctx, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
