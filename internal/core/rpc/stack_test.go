package rpc_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/dnsprovider"
	dnszonememory "github.com/meghrazchi/concord/internal/core/dnszone/memory"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	repmemory "github.com/meghrazchi/concord/internal/core/repstore/memory"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/suppression"
	"github.com/meghrazchi/concord/internal/core/template"
	"github.com/meghrazchi/concord/internal/core/tenancy"
	"github.com/meghrazchi/concord/internal/core/usage"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var identEpoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

var (
	identKeysOnce sync.Once
	identKeyPairs []domain.KeyPair
	errIdentKeys  error
)

func identTestKeys() ([]domain.KeyPair, error) {
	identKeysOnce.Do(func() { identKeyPairs, errIdentKeys = domain.GenerateKeys() })
	out := make([]domain.KeyPair, len(identKeyPairs))
	for i, kp := range identKeyPairs {
		out[i] = domain.KeyPair{Algorithm: kp.Algorithm, PublicKey: bytes.Clone(kp.PublicKey), PrivateKey: bytes.Clone(kp.PrivateKey)}
	}
	return out, errIdentKeys
}

// identStack is a Mail Core identity server over the memory store, served by
// httptest and reached through real Connect clients.
type identStack struct {
	t        *testing.T
	store    *memory.Store
	resolver *static.Resolver
	creds    *credential.Service
	orgA     model.OrgID
	orgB     model.OrgID
	adminA   string
	adminB   string

	credentials  corev1connect.CredentialServiceClient
	domains      corev1connect.DomainServiceClient
	suppressions corev1connect.SuppressionServiceClient
	audit        corev1connect.AuditServiceClient
	messages     corev1connect.MessageServiceClient
	webhooks     corev1connect.WebhookServiceClient
	usage        corev1connect.UsageServiceClient
	reputation   corev1connect.ReputationServiceClient
	rep          *reputation.Service
	dnsProviders corev1connect.DNSProviderServiceClient
	templates    corev1connect.TemplateServiceClient
	templateSvc  *template.Service
	zones        *dnszonememory.Provider
	identityURL  string // base URL of the identity mux
	logs         *bytes.Buffer
}

func newIdentStack(t *testing.T) *identStack {
	t.Helper()
	store := memory.New()
	stores := store.Stores()
	clk := clock.NewManual(identEpoch)
	ids := idgen.New(clk)
	log := slog.New(slog.DiscardHandler)
	keyManager, err := keysmemory.New(nil)
	require.NoError(t, err)
	auditSvc, err := audit.NewService(audit.Deps{Events: stores.Audit, Tx: store, Idempotency: stores.Idempotency, IDs: ids, Clock: clk})
	require.NoError(t, err)
	rec := auditSvc.Recorder()
	creds, err := credential.New(credential.Deps{
		Credentials: stores.Credentials, Organizations: stores.Organizations, Domains: stores.Domains, Idempotency: stores.Idempotency, Tx: store, Keys: keyManager,
		IDs: ids, Clock: clk, Audit: rec, Logger: log,
		Config: credential.Config{Argon2: credential.Params{Memory: 64, Time: 1, Threads: 1}},
	})
	require.NoError(t, err)
	resolver := static.New()
	doms, err := domain.New(domain.Deps{
		Credentials: creds,
		Domains:     stores.Domains, Tx: store, Idempotency: stores.Idempotency, Keys: keyManager, Resolver: resolver, IDs: ids, Clock: clk,
		Audit: rec, Logger: log, KeyGen: identTestKeys,
	})
	require.NoError(t, err)
	sups, err := suppression.New(suppression.Deps{
		Suppressions: stores.Suppressions, Tx: store, Idempotency: stores.Idempotency, IDs: ids, Clock: clk, Audit: rec,
	})
	require.NoError(t, err)

	resolver.SetIP("hooks.acme.example", netip.MustParseAddr("93.184.216.34"))
	hooks, err := webhook.New(webhook.Deps{
		Webhooks: stores.Webhooks, Tx: store, Idempotency: stores.Idempotency, Keys: keyManager, Resolver: resolver, IDs: ids, Clock: clk, Audit: rec,
	})
	require.NoError(t, err)

	use, err := usage.New(usage.Deps{Usage: stores.Usage, Clock: clk})
	require.NoError(t, err)
	plans, err := plan.Default()
	require.NoError(t, err)
	use.WithPlans(stores.Organizations, plans)
	rep, err := reputation.New(reputation.Deps{
		Store: repmemory.New(), Tx: store, Domains: stores.Domains, IDs: ids, Clock: clk, Logger: log,
	}, reputation.Config{})
	require.NoError(t, err)
	zones := dnszonememory.New()
	dnsLogs := &bytes.Buffer{}
	dnsLog := slog.New(slog.NewJSONHandler(dnsLogs, nil))
	dnsSvc, err := dnsprovider.New(dnsprovider.Deps{
		Connections: stores.DNSConnections, Domains: doms, Providers: zones, Tx: store, Idempotency: stores.Idempotency,
		Keys: keyManager, IDs: ids, Clock: clk, Audit: rec, Logger: dnsLog,
	})
	require.NoError(t, err)
	_, err = doms.NewRotator(domain.RotationConfig{}, dnsSvc) // RotateDKIM needs a rotator
	require.NoError(t, err)

	templateSvc, err := template.New(template.Deps{
		Templates: stores.Templates, Tx: store, Idempotency: stores.Idempotency, IDs: ids, Clock: clk, Audit: rec,
		Compiler: template.NewCompiler(nil, nil), Logger: log,
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: creds,
		Templates:     rpc.NewTemplateHandler(templateSvc, log),
		Credentials:   rpc.NewCredentialHandler(creds, log),
		Domains:       rpc.NewDomainHandler(doms, log),
		Suppressions:  rpc.NewSuppressionHandler(sups, nil),
		Audit:         rpc.NewAuditHandler(auditSvc, log),
		Messages:      identFakeMessages{},
		Webhooks:      rpc.NewWebhookHandler(hooks, log),
		Usage:         rpc.NewUsageHandler(use, log),
		Reputation:    rpc.NewReputationHandler(rep, log),
		DNSProviders:  rpc.NewDNSProviderHandler(dnsSvc, dnsLog),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	stack := &identStack{
		t: t, store: store, resolver: resolver, creds: creds,
		credentials:  corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL),
		domains:      corev1connect.NewDomainServiceClient(srv.Client(), srv.URL),
		suppressions: corev1connect.NewSuppressionServiceClient(srv.Client(), srv.URL),
		audit:        corev1connect.NewAuditServiceClient(srv.Client(), srv.URL),
		messages:     corev1connect.NewMessageServiceClient(srv.Client(), srv.URL),
		webhooks:     corev1connect.NewWebhookServiceClient(srv.Client(), srv.URL),
		usage:        corev1connect.NewUsageServiceClient(srv.Client(), srv.URL),
		reputation:   corev1connect.NewReputationServiceClient(srv.Client(), srv.URL),
		rep:          rep,
		dnsProviders: corev1connect.NewDNSProviderServiceClient(srv.Client(), srv.URL),
		templates:    corev1connect.NewTemplateServiceClient(srv.Client(), srv.URL),
		templateSvc:  templateSvc,
		zones:        zones,
		identityURL:  srv.URL,
		logs:         dnsLogs,
	}
	deps := tenancy.Deps{
		Organizations: stores.Organizations, Credentials: stores.Credentials, Domains: stores.Domains, Tx: store, IDs: ids,
		Clock: clk, Issuer: creds, Provisioner: doms, Audit: rec,
	}
	for i, slug := range []string{"acme", "globex"} {
		res, err := tenancy.Bootstrap(t.Context(), deps, tenancy.BootstrapInput{Slug: slug})
		require.NoError(t, err)
		if i == 0 {
			stack.orgA, stack.adminA = res.Organization.ID, res.Secret
		} else {
			stack.orgB, stack.adminB = res.Organization.ID, res.Secret
		}
	}
	return stack
}

// identAuthed wraps msg in a request carrying key as a bearer token.
func identAuthed[T any](key string, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	if key != "" {
		authn.SetBearerToken(req.Header(), key)
	}
	return req
}
