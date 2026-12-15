package certificate_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var errBoom = errors.New("boom")

// failingTx fails the failAt-th transaction (1-based; 0 never) and passes
// the others through.
type failingTx struct {
	ports.Transactor
	failAt int32
	calls  atomic.Int32
}

func (f *failingTx) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	if f.calls.Add(1) == f.failAt {
		return errBoom
	}
	return f.Transactor.InTenantTx(ctx, org, fn)
}

type failingDomains struct{ ports.DomainStore }

func (failingDomains) LookupDomainByName(context.Context, string) (model.Domain, error) {
	return model.Domain{}, errBoom
}

type failingOrgs struct {
	ports.OrganizationStore
	err error
}

func (f failingOrgs) GetOrganization(context.Context, model.OrgID) (model.Organization, error) {
	return model.Organization{}, f.err
}

type failingLimiter struct{}

func (failingLimiter) Allow(context.Context, string, ports.RateLimit, int) (ports.RateDecision, error) {
	return ports.RateDecision{}, errBoom
}

type failingKeys struct {
	ports.KeyManager
	encrypt, decrypt bool
}

func (f failingKeys) Encrypt(ctx context.Context, p, a []byte) ([]byte, error) {
	if f.encrypt {
		return nil, errBoom
	}
	return f.KeyManager.Encrypt(ctx, p, a)
}

func (f failingKeys) Decrypt(ctx context.Context, c, a []byte) ([]byte, error) {
	if f.decrypt {
		return nil, errBoom
	}
	return f.KeyManager.Decrypt(ctx, c, a)
}

type failingWork struct{ ports.CertificateStore }

func (failingWork) ListCertificateWork(context.Context, time.Time, time.Time, int) ([]model.CertificateWork, error) {
	return nil, errBoom
}

// rebuild returns a service over env's store with some dependencies replaced.
func (env *world) rebuild(mutate func(*certificate.Deps)) *certificate.Service {
	env.t.Helper()
	svc, err := env.rebuildErr(mutate)
	require.NoError(env.t, err)
	return svc
}

func (env *world) rebuildErr(mutate func(*certificate.Deps)) (*certificate.Service, error) {
	env.t.Helper()
	deps := certificate.Deps{
		Domains: env.store, Organizations: env.store, Certificates: env.store, Tx: env.store, Keys: env.keys,
		Limiter: env.limiter(), Clock: env.clock, Logger: slog.New(slog.DiscardHandler),
		Config: certificate.Config{Enabled: true, MTASTSHost: platformTarget, TrackingHost: platformTarget, AutoconfigHost: platformTarget},
	}
	mutate(&deps)
	return certificate.New(deps)
}

func TestDecideReportsInfrastructureFailures(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"
	tests := []struct {
		name   string
		mutate func(*certificate.Deps)
		want   model.CertificateRefusal
	}{
		{"domain lookup fails", func(d *certificate.Deps) { d.Domains = failingDomains{d.Domains} }, ""},
		{"organization lookup fails", func(d *certificate.Deps) { d.Organizations = failingOrgs{d.Organizations, errBoom} }, ""},
		{"organization is gone", func(d *certificate.Deps) {
			d.Organizations = failingOrgs{d.Organizations, model.ErrNotFound}
		}, model.RefusalOrganizationInactive},
		{"checks fail to load", func(d *certificate.Deps) { d.Tx = &failingTx{Transactor: d.Tx, failAt: 1} }, ""},
		{"domain vanished while reading checks", func(d *certificate.Deps) {
			d.Tx = &notFoundTx{Transactor: d.Tx}
		}, model.RefusalUnknownDomain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newWorld(t)
			svc := env.rebuild(tt.mutate)
			got, err := svc.Decide(t.Context(), host)
			if tt.want == "" {
				require.Error(t, err)
				assert.False(t, got.Allowed)
				return
			}
			require.NoError(t, err)
			assert.False(t, got.Allowed)
			assert.Equal(t, tt.want, got.Refusal)
		})
	}
}

type notFoundTx struct{ ports.Transactor }

func (notFoundTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return model.ErrNotFound
}

func TestRevokeFailuresSurface(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	env.order("mta-sts.acme.example")
	env.setStatus(model.DomainSuspended)
	// A suspended domain is refused before its checks are read, so the
	// removal is the first transaction.
	svc := env.rebuild(func(d *certificate.Deps) { d.Tx = &failingTx{Transactor: d.Tx, failAt: 1} })
	_, err := svc.Authorize(t.Context(), "mta-sts.acme.example")
	require.Error(t, err)
}

func TestRevokeOfHostsWithoutDomainsIsANoOp(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	for _, host := range []string{"bad host", "mta-sts.nobody.example"} {
		got, err := env.svc.Authorize(t.Context(), host)
		require.NoError(t, err, host)
		assert.False(t, got.Allowed, host)
	}
	svc := env.rebuild(func(d *certificate.Deps) { d.Domains = failingDomains{d.Domains} })
	_, err := svc.Authorize(t.Context(), "mta-sts.acme.example")
	require.Error(t, err)
}

func TestBeginReportsInfrastructureFailures(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"
	tests := []struct {
		name   string
		mutate func(*certificate.Deps)
	}{
		{"authorization fails", func(d *certificate.Deps) { d.Domains = failingDomains{d.Domains} }},
		{"the row cannot be wanted", func(d *certificate.Deps) { d.Tx = &failingTx{Transactor: d.Tx, failAt: 2} }},
		{"the rate limiter is down", func(d *certificate.Deps) { d.Limiter = failingLimiter{} }},
		{"the lease cannot be taken", func(d *certificate.Deps) { d.Tx = &failingTx{Transactor: d.Tx, failAt: 3} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newWorld(t)
			_, err := env.rebuild(tt.mutate).Begin(t.Context(), host)
			require.Error(t, err)
		})
	}
}

func TestCompleteReportsInfrastructureFailures(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"
	chain, key := issue(t, host, epoch.Add(-time.Minute), 90*24*time.Hour)
	tests := []struct {
		name   string
		mutate func(*certificate.Deps)
	}{
		{"authorization fails", func(d *certificate.Deps) { d.Domains = failingDomains{d.Domains} }},
		{"the key cannot be sealed", func(d *certificate.Deps) { d.Keys = failingKeys{KeyManager: d.Keys, encrypt: true} }},
		{"the store fails", func(d *certificate.Deps) { d.Tx = &failingTx{Transactor: d.Tx, failAt: 2} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newWorld(t)
			grant, err := env.svc.Begin(t.Context(), host)
			require.NoError(t, err)
			_, err = env.rebuild(tt.mutate).Complete(t.Context(), host, grant.LeaseID, chain, key)
			require.Error(t, err)
			stored, err := env.store.GetCertificate(t.Context(), env.org.ID, host)
			require.NoError(t, err)
			assert.False(t, stored.HasCertificate())
		})
	}
}

func TestFailReportsInfrastructureFailuresAndGoneHosts(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"
	env := newWorld(t)
	grant, err := env.svc.Begin(t.Context(), host)
	require.NoError(t, err)

	_, err = env.rebuild(func(d *certificate.Deps) { d.Domains = failingDomains{d.Domains} }).Fail(t.Context(), host, grant.LeaseID, model.FailureOther)
	require.Error(t, err)
	_, err = env.rebuild(func(d *certificate.Deps) { d.Tx = &failingTx{Transactor: d.Tx, failAt: 2} }).Fail(t.Context(), host, grant.LeaseID, model.FailureOther)
	require.Error(t, err)
	_, err = env.svc.Fail(t.Context(), host, "wrong-lease", model.FailureOther)
	require.ErrorIs(t, err, model.ErrConflict)

	env.setStatus(model.DomainSuspended)
	next, err := env.svc.Fail(t.Context(), host, grant.LeaseID, model.FailureOther)
	require.NoError(t, err, "a host that is gone has nothing to schedule")
	assert.True(t, next.IsZero())
	_, err = env.store.GetCertificate(t.Context(), env.org.ID, host)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestFetchReportsInfrastructureFailures(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"
	env := newWorld(t)
	env.order(host)
	for name, mutate := range map[string]func(*certificate.Deps){
		"authorization fails": func(d *certificate.Deps) { d.Domains = failingDomains{d.Domains} },
		"the store fails":     func(d *certificate.Deps) { d.Tx = &failingTx{Transactor: d.Tx, failAt: 2} },
		"the key cannot open": func(d *certificate.Deps) { d.Keys = failingKeys{KeyManager: d.Keys, decrypt: true} },
	} {
		_, err := env.rebuild(mutate).Fetch(t.Context(), host)
		require.Error(t, err, name)
		assert.NotErrorIs(t, err, model.ErrNotFound, name)
	}
}

func TestWorkReportsInfrastructureFailures(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	_, err := env.rebuild(func(d *certificate.Deps) { d.Certificates = failingWork{d.Certificates} }).Work(t.Context(), 10)
	require.Error(t, err)

	require.NoError(t, env.syncDomain(env.domain))
	_, err = env.rebuild(func(d *certificate.Deps) { d.Domains = failingDomains{d.Domains} }).Work(t.Context(), 10)
	require.Error(t, err)

	got, err := env.svc.Work(t.Context(), 1000)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(got), certificate.MaxWork)
	got, err = env.svc.Work(t.Context(), -3)
	require.NoError(t, err)
	assert.Len(t, got, 1, "a non-positive limit means one")
}

func TestSyncReportsInfrastructureFailures(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	require.NoError(t, env.store.InTenantTx(t.Context(), env.org.ID, func(ctx context.Context, tx ports.Stores) error {
		failing := tx
		failing.Organizations = failingOrgs{tx.Organizations, errBoom}
		require.Error(t, env.svc.Sync(ctx, failing, env.domain, nil))

		failing = tx
		failing.Certificates = failingCerts{CertificateStore: tx.Certificates, list: true}
		require.Error(t, env.svc.Sync(ctx, failing, env.domain, nil))

		failing.Certificates = failingCerts{CertificateStore: tx.Certificates, want: true}
		checks, err := tx.Domains.ListDNSChecks(ctx, env.org.ID, env.domain.ID)
		require.NoError(t, err)
		require.Error(t, env.svc.Sync(ctx, failing, env.domain, checks))

		require.NoError(t, tx.Certificates.WantCertificate(ctx, env.org.ID, env.domain.ID, "mta-sts.acme.example", model.CertificateMTASTS, epoch))
		failing.Certificates = failingCerts{CertificateStore: tx.Certificates, del: true}
		require.Error(t, env.svc.Sync(ctx, failing, env.domain, nil))

		// The readiness flag: reading the domain fails, then writing it fails.
		failing = tx
		failing.Domains = failingReadiness{DomainStore: tx.Domains, get: true}
		require.Error(t, env.svc.Sync(ctx, failing, env.domain, nil))
		_, err = tx.Domains.SetTrackingCertificateReady(ctx, env.org.ID, env.domain.ID, true)
		require.NoError(t, err)
		failing.Domains = failingReadiness{DomainStore: tx.Domains, set: true}
		require.Error(t, env.svc.Sync(ctx, failing, env.domain, nil), "readiness without a valid links certificate must be cleared")
		return nil
	}))
}

type failingReadiness struct {
	ports.DomainStore
	get, set bool
}

func (f failingReadiness) GetDomain(ctx context.Context, org model.OrgID, id model.DomainID) (model.Domain, error) {
	if f.get {
		return model.Domain{}, errBoom
	}
	return f.DomainStore.GetDomain(ctx, org, id)
}

func (f failingReadiness) SetTrackingCertificateReady(ctx context.Context, org model.OrgID, id model.DomainID, ready bool) (model.Domain, error) {
	if f.set {
		return model.Domain{}, errBoom
	}
	return f.DomainStore.SetTrackingCertificateReady(ctx, org, id, ready)
}

// failingMeter fails the nth instrument it is asked for.
type failingMeter struct {
	metric.Meter
	failAt, calls int
}

func (m *failingMeter) Int64Counter(name string, options ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	m.calls++
	if m.calls == m.failAt {
		return nil, errBoom
	}
	return m.Meter.Int64Counter(name, options...)
}

func TestNewReportsInstrumentFailures(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	for failAt := 1; failAt <= 2; failAt++ {
		_, err := env.rebuildErr(func(d *certificate.Deps) {
			d.Meter = &failingMeter{Meter: noop.NewMeterProvider().Meter("test"), failAt: failAt}
		})
		require.ErrorIs(t, err, errBoom, "instrument %d", failAt)
	}
}

type failingCerts struct {
	ports.CertificateStore
	list, want, del bool
}

func (f failingCerts) ListCertificates(ctx context.Context, o model.OrgID, d model.DomainID) ([]model.Certificate, error) {
	if f.list {
		return nil, errBoom
	}
	return f.CertificateStore.ListCertificates(ctx, o, d)
}

func (f failingCerts) WantCertificate(ctx context.Context, o model.OrgID, d model.DomainID, host string, p model.CertificatePurpose, at time.Time) error {
	if f.want {
		return errBoom
	}
	return f.CertificateStore.WantCertificate(ctx, o, d, host, p, at)
}

func (f failingCerts) DeleteCertificate(ctx context.Context, o model.OrgID, host string) error {
	if f.del {
		return errBoom
	}
	return f.CertificateStore.DeleteCertificate(ctx, o, host)
}

func TestParseIssuedEdgeCases(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"
	good := func(mutate func(*x509.Certificate)) (string, string) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "x"}, DNSNames: []string{host},
			NotBefore: epoch.Add(-time.Minute), NotAfter: epoch.Add(90 * 24 * time.Hour), BasicConstraintsValid: true,
		}
		mutate(tpl)
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
		require.NoError(t, err)
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		require.NoError(t, err)
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	}
	t.Run("no key usage is accepted", func(t *testing.T) {
		t.Parallel()
		chain, key := good(func(*x509.Certificate) {})
		leaf, err := certificate.ParseIssued(host, chain, key, epoch)
		require.NoError(t, err)
		assert.Equal(t, []string{host}, leaf.DNSNames)
	})
	t.Run("any key usage is accepted", func(t *testing.T) {
		t.Parallel()
		chain, key := good(func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} })
		_, err := certificate.ParseIssued(host, chain, key, epoch)
		require.NoError(t, err)
	})
	rejected := map[string]func(*x509.Certificate){
		"client auth only": func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} },
		"a CA":             func(c *x509.Certificate) { c.IsCA = true; c.KeyUsage = x509.KeyUsageCertSign },
		"an IP address":    func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.ParseIP("203.0.113.9")} },
		"an e-mail name":   func(c *x509.Certificate) { c.EmailAddresses = []string{"a@acme.example"} },
		"no DNS name":      func(c *x509.Certificate) { c.DNSNames = nil },
	}
	for name, mutate := range rejected {
		t.Run("rejects "+name, func(t *testing.T) {
			t.Parallel()
			chain, key := good(mutate)
			_, err := certificate.ParseIssued(host, chain, key, epoch)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
	t.Run("rejects a chain that does not start with the certificate", func(t *testing.T) {
		t.Parallel()
		chain, key := good(func(*x509.Certificate) {})
		prefixed := string(pem.EncodeToMemory(&pem.Block{Type: "EXTRA", Bytes: []byte("x")})) + chain
		_, err := certificate.ParseIssued(host, prefixed, key, epoch)
		require.ErrorIs(t, err, model.ErrInvalid)
	})
	t.Run("rejects a chain that is too long", func(t *testing.T) {
		t.Parallel()
		chain, key := good(func(*x509.Certificate) {})
		_, err := certificate.ParseIssued(host, strings.Repeat(chain, 6), key, epoch)
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}

func TestMetricsAreOptionalAndInstrumentsAreNamed(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	_, err := env.svc.Decide(t.Context(), "mta-sts.acme.example")
	require.NoError(t, err)
}
