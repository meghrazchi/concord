package edgecert_test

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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/edgecert"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// fakeCore is an in-memory edgecert.Core.
type fakeCore struct {
	mu        sync.Mutex
	allowed   map[string]bool
	bundles   map[string]edgecert.Bundle
	work      []edgecert.Work
	outcome   edgecert.Outcome
	authErr   error
	getErr    error
	beginErr  error
	workErr   error
	completeE error

	authorizeCalls, getCalls int
	completed                map[string]edgecert.Bundle
	failed                   []edgecert.FailureClass
	leases                   int
}

func newFakeCore(allowed ...string) *fakeCore {
	core := &fakeCore{allowed: map[string]bool{}, bundles: map[string]edgecert.Bundle{}, completed: map[string]edgecert.Bundle{}, outcome: edgecert.OutcomeGranted}
	for _, host := range allowed {
		core.allowed[host] = true
	}
	return core
}

func (f *fakeCore) Authorize(_ context.Context, host string) (edgecert.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authorizeCalls++
	if f.authErr != nil {
		return edgecert.Decision{}, f.authErr
	}
	return edgecert.Decision{Allowed: f.allowed[host], Refusal: "unknown_domain"}, nil
}

func (f *fakeCore) Get(_ context.Context, host string) (edgecert.Bundle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.getErr != nil {
		return edgecert.Bundle{}, f.getErr
	}
	bundle, ok := f.bundles[host]
	if !ok || !f.allowed[host] {
		return edgecert.Bundle{}, edgecert.ErrNoCertificate
	}
	return bundle, nil
}

func (f *fakeCore) Begin(context.Context, string) (edgecert.Grant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beginErr != nil {
		return edgecert.Grant{}, f.beginErr
	}
	f.leases++
	return edgecert.Grant{Outcome: f.outcome, LeaseID: "lease"}, nil
}

func (f *fakeCore) Complete(_ context.Context, host, _ string, bundle edgecert.Bundle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.completeE != nil {
		return f.completeE
	}
	f.completed[host] = bundle
	f.bundles[host] = bundle
	return nil
}

func (f *fakeCore) Fail(_ context.Context, _, _ string, class edgecert.FailureClass) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = append(f.failed, class)
	return nil
}

func (f *fakeCore) Work(context.Context, int) ([]edgecert.Work, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.work, f.workErr
}

func (f *fakeCore) set(mutate func(*fakeCore)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mutate(f)
}

// fakeIssuer is an edgecert.Issuer that signs self-signed certificates.
type fakeIssuer struct {
	mu    sync.Mutex
	now   func() time.Time
	err   error
	calls []string
	life  time.Duration
}

func (f *fakeIssuer) Obtain(_ context.Context, host string) (edgecert.Bundle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, host)
	if f.err != nil {
		return edgecert.Bundle{}, f.err
	}
	life := f.life
	if life == 0 {
		life = 90 * 24 * time.Hour
	}
	return selfSigned(host, f.now().Add(-time.Minute), life), nil
}

func (f *fakeIssuer) KeyAuthorization(token string) (string, error) { return token + ".thumb", nil }

func (f *fakeIssuer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func selfSigned(host string, notBefore time.Time, life time.Duration) edgecert.Bundle {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: notBefore, NotAfter: notBefore.Add(life), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		panic(err)
	}
	return edgecert.Bundle{
		ChainPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		KeyPEM:   string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		NotAfter: notBefore.Add(life),
	}
}

type rig struct {
	manager *edgecert.Manager
	core    *fakeCore
	issuer  *fakeIssuer
	clock   *clock.Manual
}

func newRig(t *testing.T, core *fakeCore) *rig {
	t.Helper()
	return newRigWith(t, core, edgecert.Config{})
}

func newRigWith(t *testing.T, core *fakeCore, cfg edgecert.Config) *rig {
	t.Helper()
	clk := clock.NewManual(epoch)
	issuer := &fakeIssuer{now: clk.Now}
	manager, err := edgecert.New(edgecert.Deps{
		Core: core, Issuer: issuer, Clock: clk, Logger: slog.New(slog.DiscardHandler), Config: cfg,
	})
	require.NoError(t, err)
	return &rig{manager: manager, core: core, issuer: issuer, clock: clk}
}

var errBoom = errors.New("boom")

func contextWithCancel(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(parent)
}
