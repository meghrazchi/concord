package app

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/workloadid"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// Workload identity modes (CONCORD_WORKLOAD_IDENTITY).
const (
	// workloadIdentityOff does not check callers' workload tokens (dev and
	// compose have no Kubernetes). Refused when CONCORD_ENV=prod.
	workloadIdentityOff = "off"
	// workloadIdentityEnforce requires a valid workload token and an
	// allow-list entry on every RPC (internal/core/workloadid).
	workloadIdentityEnforce = "enforce"
)

// workloadIdentityModes lists the accepted values of CONCORD_WORKLOAD_IDENTITY.
var workloadIdentityModes = []string{workloadIdentityOff, workloadIdentityEnforce}

// workloadAPITimeout bounds one request to the Kubernetes API server for the
// OIDC discovery document and the signing keys.
const workloadAPITimeout = 5 * time.Second

// WorkloadEnv holds the variables of the workload identity check
// (CONCORD_WORKLOAD_*, ADR-022 addendum).
type WorkloadEnv struct {
	// WorkloadIdentity is off or enforce (CONCORD_WORKLOAD_IDENTITY). Prod
	// refuses off.
	WorkloadIdentity string `env:"WORKLOAD_IDENTITY" envDefault:"off"`
	// WorkloadTrustDomain is the SPIFFE trust domain of the cluster
	// (CONCORD_WORKLOAD_TRUST_DOMAIN).
	WorkloadTrustDomain string `env:"WORKLOAD_TRUST_DOMAIN" envDefault:"cluster.local"`
	// WorkloadNamespace is the namespace the adapters run in
	// (CONCORD_WORKLOAD_NAMESPACE); required with enforce.
	WorkloadNamespace string `env:"WORKLOAD_NAMESPACE"`
	// WorkloadIssuer is the cluster's service account issuer, the "iss" of
	// the tokens and the issuer its discovery document announces
	// (CONCORD_WORKLOAD_ISSUER).
	WorkloadIssuer string `env:"WORKLOAD_ISSUER" envDefault:"https://kubernetes.default.svc.cluster.local"`
	// WorkloadAPIURL is the Kubernetes API server the signing keys are read
	// from (CONCORD_WORKLOAD_API_URL).
	WorkloadAPIURL string `env:"WORKLOAD_API_URL" envDefault:"https://kubernetes.default.svc"`
	// WorkloadAPITokenFile is the core's own service account token, sent to
	// the API server (CONCORD_WORKLOAD_API_TOKEN_FILE). It is not the token
	// adapters present: that one has the audience concord-core.
	WorkloadAPITokenFile string `env:"WORKLOAD_API_TOKEN_FILE" envDefault:"/var/run/secrets/concord/kube-api/token"`
	// WorkloadAPICAFile is the cluster CA that signs the API server's
	// certificate (CONCORD_WORKLOAD_API_CA_FILE).
	WorkloadAPICAFile string `env:"WORKLOAD_API_CA_FILE" envDefault:"/var/run/secrets/concord/kube-api/ca.crt"`
}

// validateWorkloadIdentity checks the workload identity variables and the
// production rule: prod must enforce it, like the local key driver is refused
// there (validateKeys).
func (c *Config) validateWorkloadIdentity() []error {
	var errs []error
	switch c.WorkloadIdentity {
	case "", workloadIdentityOff: // the zero value is off
		if c.Env == config.EnvProd {
			errs = append(errs, config.Invalid("WORKLOAD_IDENTITY", "off is not allowed when CONCORD_ENV=prod (callers are checked against the per-RPC allow-list: use enforce)"))
		}
	case workloadIdentityEnforce:
		errs = append(errs, c.validateWorkloadEnforcement()...)
	default:
		errs = append(errs, config.Invalid("WORKLOAD_IDENTITY", "must be one of "+strings.Join(workloadIdentityModes, ", ")))
	}
	return errs
}

func (c *Config) validateWorkloadEnforcement() []error {
	var errs []error
	for _, required := range []struct{ variable, value string }{
		{"WORKLOAD_NAMESPACE", c.WorkloadNamespace},
		{"WORKLOAD_TRUST_DOMAIN", c.WorkloadTrustDomain},
		{"WORKLOAD_ISSUER", c.WorkloadIssuer},
		{"WORKLOAD_API_URL", c.WorkloadAPIURL},
	} {
		if strings.TrimSpace(required.value) == "" {
			errs = append(errs, config.Invalid(required.variable, "is required when CONCORD_WORKLOAD_IDENTITY=enforce"))
		}
	}
	if c.Env == config.EnvProd && !strings.HasPrefix(strings.ToLower(c.WorkloadAPIURL), "https://") {
		errs = append(errs, config.Invalid("WORKLOAD_API_URL", "must use https when CONCORD_ENV=prod"))
	}
	return errs
}

// workloadInterceptors returns the interceptor that enforces the allow-list;
// none when the mode is off.
func workloadInterceptors(cfg Config, meter metric.Meter, logger *slog.Logger) ([]connect.Interceptor, error) {
	if cfg.WorkloadIdentity != workloadIdentityEnforce {
		return nil, nil
	}
	httpClient, err := workloadid.NewHTTPClient(cfg.WorkloadAPICAFile, workloadAPITimeout)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	keys, err := workloadid.NewRemoteKeys(workloadid.RemoteKeysConfig{
		APIURL: cfg.WorkloadAPIURL, Issuer: cfg.WorkloadIssuer, TokenFile: cfg.WorkloadAPITokenFile, HTTPClient: httpClient,
	})
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	verifier, err := workloadid.NewVerifier(keys, workloadid.VerifierConfig{Issuer: cfg.WorkloadIssuer, Audience: workload.Audience})
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	enforce, err := workloadid.NewInterceptor(workloadid.InterceptorConfig{
		Verifier: verifier, TrustDomain: cfg.WorkloadTrustDomain, Namespace: cfg.WorkloadNamespace, Meter: meter, Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	return []connect.Interceptor{enforce}, nil
}
