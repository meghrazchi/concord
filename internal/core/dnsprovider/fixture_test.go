package dnsprovider

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/dnszone/memory"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	storememory "github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// secretToken is the provider token of the test zones. Tests assert it
// never appears in logs, errors or results.
const secretToken = "canary-provider-credential"

var (
	keysOnce sync.Once
	keyPairs []domain.KeyPair
	errKeys  error
)

// testKeys generates one real DKIM key set per test binary.
func testKeys() ([]domain.KeyPair, error) {
	keysOnce.Do(func() { keyPairs, errKeys = domain.GenerateKeys() })
	if errKeys != nil {
		return nil, errKeys
	}
	out := make([]domain.KeyPair, len(keyPairs))
	for i, kp := range keyPairs {
		out[i] = domain.KeyPair{Algorithm: kp.Algorithm, PublicKey: bytes.Clone(kp.PublicKey), PrivateKey: bytes.Clone(kp.PrivateKey)}
	}
	return out, nil
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	t        *testing.T
	stores   ports.Stores
	clock    *clock.Manual
	ids      *idgen.Generator
	keys     ports.KeyManager
	resolver *static.Resolver
	zones    *memory.Provider
	domains  *domain.Service
	svc      *Service
	logs     *syncBuffer
	orgA     model.OrgID
	orgB     model.OrgID
	adminA   model.Principal
	adminB   model.Principal
	domA     model.Domain
	domB     model.Domain
}

type opt func(*Deps)

func newFixture(t *testing.T, opts ...opt) *fixture {
	t.Helper()
	stores := storememory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	keys, err := keysmemory.New(nil)
	require.NoError(t, err)
	resolver := static.New()
	resolver.SetTXT("spf.concord.example", "v=spf1 ip4:192.0.2.0/24 -all")
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := audit.NewRecorder(ids, clk)
	doms, err := domain.New(domain.Deps{
		Credentials: domain.NoInvalidation{},
		Domains:     stores.Stores().Domains, Tx: stores, Idempotency: stores.Stores().Idempotency, Keys: keys, Resolver: resolver,
		IDs: ids, Clock: clk, Audit: rec, Logger: logger, KeyGen: testKeys,
	})
	require.NoError(t, err)
	zones := memory.New()
	d := Deps{
		Connections: stores.Stores().DNSConnections, Domains: doms, Providers: zones, Tx: stores, Idempotency: stores.Stores().Idempotency,
		Keys: keys, IDs: ids, Clock: clk, Audit: rec, Logger: logger,
	}
	for _, o := range opts {
		o(&d)
	}
	svc, err := New(d)
	require.NoError(t, err)
	f := &fixture{
		t: t, stores: stores.Stores(), clock: clk, ids: ids, keys: keys, resolver: resolver, zones: zones, domains: doms, svc: svc, logs: logs,
	}
	f.orgA, f.orgB = f.newOrg("acme"), f.newOrg("globex")
	f.adminA = model.Principal{OrgID: f.orgA, CredentialID: "key_a", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	f.adminB = model.Principal{OrgID: f.orgB, CredentialID: "key_b", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	f.domA = f.createDomain(f.adminA, "acme.com")
	f.domB = f.createDomain(f.adminB, "globex.com")
	zones.AddZone("acme.com", secretToken)
	zones.AddZone("globex.com", secretToken+"-b")
	return f
}

func (f *fixture) newOrg(slug string) model.OrgID {
	u, err := f.ids.NewUUID()
	require.NoError(f.t, err)
	id := model.NewOrgID(u)
	require.NoError(f.t, f.stores.Organizations.CreateOrganization(f.t.Context(), model.Organization{
		ID: id, Slug: slug, Name: slug, TrustTier: model.TrustProbation, CreatedAt: epoch,
	}))
	return id
}

func (f *fixture) createDomain(p model.Principal, name string) model.Domain {
	d, _, err := f.domains.Create(f.t.Context(), p, domain.CreateInput{Name: name})
	require.NoError(f.t, err)
	return d
}

func (f *fixture) connect(p model.Principal, d model.Domain, token string) model.DNSConnection {
	f.t.Helper()
	c, err := f.svc.Connect(f.t.Context(), p, ConnectInput{
		DomainID: string(d.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": token},
	})
	require.NoError(f.t, err)
	return c
}

// failingAppends wraps a provider so appends fail with code while the
// counter is positive.
type failingAppends struct {
	ports.DNSProviders
	code  model.DNSProviderErrorCode
	mu    sync.Mutex
	fails int
}

func (p *failingAppends) Open(provider string, creds map[string]string) (ports.DNSZoneClient, error) {
	c, err := p.DNSProviders.Open(provider, creds)
	if err != nil {
		return nil, err
	}
	return &failingClient{DNSZoneClient: c, p: p}, nil
}

type failingClient struct {
	ports.DNSZoneClient
	p *failingAppends
}

func (c *failingClient) AppendRecords(ctx context.Context, zone string, recs []model.ZoneRecord) error {
	c.p.mu.Lock()
	fail := c.p.fails > 0
	if fail {
		c.p.fails--
	}
	c.p.mu.Unlock()
	if fail {
		return &model.DNSProviderError{Code: c.p.code}
	}
	return c.DNSZoneClient.AppendRecords(ctx, zone, recs)
}
