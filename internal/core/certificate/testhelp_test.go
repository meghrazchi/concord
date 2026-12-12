package certificate_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/certificate"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

const platformTarget = "edge.concord.example"

// world is a memory store with one organization and one active domain whose
// four CNAMEs are verified.
type world struct {
	t      *testing.T
	store  *memory.Store
	clock  *clock.Manual
	svc    *certificate.Service
	keys   *keysmemory.KeyManager
	limit  *ratememory.Limiter
	org    model.Organization
	domain model.Domain
}

type worldOption func(*certificate.Config)

func newWorld(t *testing.T, options ...worldOption) *world {
	t.Helper()
	store := memory.New()
	clk := clock.NewManual(epoch)
	keys, err := keysmemory.New(rand.Reader)
	require.NoError(t, err)
	limit := ratememory.New(clk)
	cfg := certificate.Config{Enabled: true, MTASTSHost: platformTarget, TrackingHost: platformTarget, AutoconfigHost: platformTarget}
	for _, option := range options {
		option(&cfg)
	}
	svc, err := certificate.New(certificate.Deps{
		Domains: store, Organizations: store, Certificates: store, Tx: store, Keys: keys,
		Limiter: limit, Clock: clk, Logger: slog.New(slog.DiscardHandler), Config: cfg,
	})
	require.NoError(t, err)
	env := &world{t: t, store: store, clock: clk, svc: svc, keys: keys, limit: limit}
	env.org = model.Organization{ID: model.NewOrgID(newUUID(t)), Slug: "acme", Name: "Acme", TrustTier: model.TrustProbation, DailySendQuota: 100, CreatedAt: epoch}
	require.NoError(t, store.CreateOrganization(t.Context(), env.org))
	env.domain = env.addDomain("acme.example")
	return env
}

func newUUID(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(epoch, rand.Reader)
	require.NoError(t, err)
	return u
}

// addDomain stores an active, verified domain with every CNAME verified.
func (env *world) addDomain(name string) model.Domain {
	env.t.Helper()
	d := model.Domain{ID: model.NewDomainID(newUUID(env.t)), OrgID: env.org.ID, Name: name, Status: model.DomainActive, VerifyToken: "t", DKIMSelector: "s1", CreatedAt: epoch, VerifiedAt: epoch}
	require.NoError(env.t, env.store.CreateDomain(env.t.Context(), env.org.ID, d))
	_, err := env.store.UpdateDomainStatus(env.t.Context(), env.org.ID, d.ID, model.DomainActive, epoch)
	require.NoError(env.t, err)
	env.putChecks(d, model.DNSCheckVerified)
	return d
}

func cname(purpose model.DNSRecordPurpose, host string, status model.DNSCheckStatus) model.DNSCheck {
	return model.DNSCheck{Record: model.DNSRecord{Purpose: purpose, Type: model.DNSTypeCNAME, Name: host, Value: platformTarget}, Status: status}
}

func (env *world) putChecks(d model.Domain, status model.DNSCheckStatus) {
	env.t.Helper()
	require.NoError(env.t, env.store.PutDNSChecks(env.t.Context(), env.org.ID, d.ID, []model.DNSCheck{
		{Record: model.DNSRecord{Purpose: model.DNSMTASTS, Type: model.DNSTypeTXT, Name: "_mta-sts." + d.Name}, Status: model.DNSCheckVerified},
		cname(model.DNSMTASTS, "mta-sts."+d.Name, status),
		cname(model.DNSTracking, "links."+d.Name, status),
		cname(model.DNSClientConfig, "autoconfig."+d.Name, status),
		cname(model.DNSClientConfig, "autodiscover."+d.Name, status),
	}))
}

// issue creates a certificate for host valid from now for lifetime.
func issue(t *testing.T, host string, notBefore time.Time, lifetime time.Duration) (chainPEM, keyPEM string) {
	t.Helper()
	return issueNames(t, []string{host}, notBefore, lifetime)
}

func issueNames(t *testing.T, names []string, notBefore time.Time, lifetime time.Duration) (chainPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "leaf"}, DNSNames: names,
		NotBefore: notBefore, NotAfter: notBefore.Add(lifetime), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

// order runs Begin and Complete for host with a fresh 90-day certificate.
func (env *world) order(host string) {
	env.t.Helper()
	grant, err := env.svc.Begin(env.t.Context(), host)
	require.NoError(env.t, err)
	require.Equal(env.t, certificate.OutcomeGranted, grant.Outcome)
	chain, key := issue(env.t, host, env.clock.Now().Add(-time.Minute), 90*24*time.Hour)
	_, err = env.svc.Complete(env.t.Context(), host, grant.LeaseID, chain, key)
	require.NoError(env.t, err)
}

func (env *world) limiter() *ratememory.Limiter { return env.limit }
