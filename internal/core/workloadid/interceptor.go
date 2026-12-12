package workloadid

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// TokenVerifier turns a workload token into the identity it names.
type TokenVerifier interface {
	Verify(ctx context.Context, rawToken string) (Identity, error)
}

// Why a call was refused, the "reason" attribute of the refusal metric.
const (
	refusalMissingToken    = "missing_token"
	refusalInvalidToken    = "invalid_token"
	refusalKeysUnavailable = "keys_unavailable"
	refusalNotAllowed      = "not_allowed"

	// callerUnknown labels refusals of calls without a valid token, and
	// callerOther those of a valid token of a workload the table does not
	// know: a metric label must never be chosen by the caller.
	callerUnknown = "unknown"
	callerOther   = "other"
)

// InterceptorConfig configures NewInterceptor.
type InterceptorConfig struct {
	// Verifier checks the token; required.
	Verifier TokenVerifier
	// TrustDomain is the SPIFFE trust domain of the cluster (cluster.local).
	TrustDomain string
	// Namespace is the namespace the adapters run in: a service account of
	// another namespace is refused even when its name is on the list.
	Namespace string
	// Meter records refusals; nil records nothing.
	Meter metric.Meter
	// Logger receives refusals (SPIFFE ID and procedure only, never the
	// token); required.
	Logger *slog.Logger
}

// interceptor enforces the allow-list on every handler.
type interceptor struct {
	verifier    TokenVerifier
	trustDomain string
	namespace   string
	logger      *slog.Logger
	refusals    metric.Int64Counter
	known       []Workload
}

var _ connect.Interceptor = (*interceptor)(nil)

// NewInterceptor returns the interceptor that requires a valid workload token
// and an allow-list entry for the called procedure on every unary and
// streaming handler: no token or an invalid one is UNAUTHENTICATED (or
// UNAVAILABLE when the cluster's keys cannot be fetched), a valid token of a
// workload the procedure does not list is PERMISSION_DENIED. Client calls
// pass through.
func NewInterceptor(cfg InterceptorConfig) (connect.Interceptor, error) {
	if cfg.Verifier == nil || cfg.TrustDomain == "" || cfg.Namespace == "" || cfg.Logger == nil {
		return nil, errors.New("workloadid: a verifier, trust domain, namespace and logger are required")
	}
	meter := cfg.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("workloadid")
	}
	refusals, err := meter.Int64Counter("concord_workload_refusals_total",
		metric.WithDescription("Core calls refused by the workload allow-list, by procedure, caller workload and reason."))
	if err != nil {
		return nil, fmt.Errorf("workloadid: metrics: %w", err)
	}
	return &interceptor{
		verifier: cfg.Verifier, trustDomain: cfg.TrustDomain, namespace: cfg.Namespace,
		logger: cfg.Logger, refusals: refusals, known: Workloads(),
	}, nil
}

// check authenticates the caller of procedure from the request header and
// returns nil when the call may proceed.
func (i *interceptor) check(ctx context.Context, procedure string, header http.Header) error {
	rawToken := header.Get(workload.HeaderName)
	if rawToken == "" {
		i.refuse(ctx, procedure, callerUnknown, refusalMissingToken)
		return reason.Errorf(reason.Unauthenticated, "a workload identity token is required")
	}
	identity, err := i.verifier.Verify(ctx, rawToken)
	switch {
	case errors.Is(err, ErrKeysUnavailable):
		i.logger.ErrorContext(ctx, "workload token keys unavailable", "procedure", procedure, "error", err)
		i.refuse(ctx, procedure, callerUnknown, refusalKeysUnavailable)
		return reason.Errorf(reason.Unavailable, "workload identity cannot be verified, retry later")
	case err != nil:
		i.refuse(ctx, procedure, callerUnknown, refusalInvalidToken)
		return reason.Errorf(reason.Unauthenticated, "the workload identity token is invalid")
	}
	if identity.Namespace == i.namespace && slices.Contains(AllowedWorkloads(procedure), identity.Workload()) {
		return nil
	}
	i.logger.WarnContext(ctx, "workload not allowed to call procedure",
		"spiffe_id", identity.SPIFFEID(i.trustDomain), "procedure", procedure)
	i.refuse(ctx, procedure, i.callerLabel(identity), refusalNotAllowed)
	return reason.Errorf(reason.UnauthorizedScope, "this workload may not call this procedure")
}

// callerLabel is the metric label of a verified caller: its workload name
// when the table knows it (in the configured namespace), "other" otherwise.
func (i *interceptor) callerLabel(identity Identity) string {
	if identity.Namespace == i.namespace && slices.Contains(i.known, identity.Workload()) {
		return string(identity.Workload())
	}
	return callerOther
}

func (i *interceptor) refuse(ctx context.Context, procedure, caller, why string) {
	i.refusals.Add(ctx, 1, metric.WithAttributes(
		attribute.String("procedure", procedure),
		attribute.String("caller", caller),
		attribute.String("reason", why),
	))
}

// WrapUnary implements connect.Interceptor.
func (i *interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		if err := i.check(ctx, req.Spec().Procedure, req.Header()); err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

// WrapStreamingClient implements connect.Interceptor (no-op).
func (*interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

// WrapStreamingHandler implements connect.Interceptor.
func (i *interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if err := i.check(ctx, conn.Spec().Procedure, conn.RequestHeader()); err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
