package domain

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

var (
	keysOnce sync.Once
	keyPairs []KeyPair
	errKeys  error
)

// testKeys generates one real key set per test binary and hands out copies
// (Create clears the private keys after sealing them).
func testKeys() ([]KeyPair, error) {
	keysOnce.Do(func() { keyPairs, errKeys = GenerateKeys() })
	if errKeys != nil {
		return nil, errKeys
	}
	out := make([]KeyPair, len(keyPairs))
	for i, kp := range keyPairs {
		out[i] = KeyPair{Algorithm: kp.Algorithm, PublicKey: bytes.Clone(kp.PublicKey), PrivateKey: bytes.Clone(kp.PrivateKey)}
	}
	return out, nil
}

type fixture struct {
	t        testing.TB
	mem      *memory.Store
	revoked  *invalidated
	stores   ports.Stores
	clock    *clock.Manual
	ids      *idgen.Generator
	keys     ports.KeyManager
	resolver *static.Resolver
	svc      *Service
	orgA     model.OrgID
	orgB     model.OrgID
	adminA   model.Principal
	adminB   model.Principal
}

// invalidated records the credentials whose cached authentication was ended.
type invalidated struct {
	mu  sync.Mutex
	ids []model.CredentialID
}

func (i *invalidated) InvalidateCredential(_ context.Context, _ model.OrgID, id model.CredentialID) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ids = append(i.ids, id)
}

func (i *invalidated) all() []model.CredentialID {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]model.CredentialID(nil), i.ids...)
}

type opt func(*Deps)

func newFixture(tb testing.TB, opts ...opt) *fixture {
	tb.Helper()
	store := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	keyManager, err := keysmemory.New(nil)
	require.NoError(tb, err)
	resolver := static.New()
	revoked := &invalidated{}
	d := Deps{
		Credentials: revoked, Domains: store.Stores().Domains, Disputes: store.Stores().Disputes, Tx: store, Idempotency: store.Stores().Idempotency, Keys: keyManager, Resolver: resolver,
		IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Logger: slog.New(slog.DiscardHandler),
		KeyGen: testKeys,
	}
	for _, o := range opts {
		o(&d)
	}
	svc, err := New(d)
	require.NoError(tb, err)
	f := &fixture{t: tb, mem: store, revoked: revoked, stores: store.Stores(), clock: clk, ids: ids, keys: keyManager, resolver: resolver, svc: svc}
	f.orgA, f.orgB = f.newOrg("acme"), f.newOrg("globex")
	f.adminA = model.Principal{OrgID: f.orgA, CredentialID: "key_a", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	f.adminB = model.Principal{OrgID: f.orgB, CredentialID: "key_b", Kind: model.CredentialLive, Scopes: model.AllScopes()}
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

func (f *fixture) create(p model.Principal, name string) (model.Domain, []model.DNSRecord) {
	d, plan, err := f.svc.Create(f.t.Context(), p, CreateInput{Name: name})
	require.NoError(f.t, err)
	return d, plan
}

// publish publishes every record of plan in the static resolver.
func (f *fixture) publish(plan []model.DNSRecord) {
	txt := map[string][]string{}
	var mxRecords []model.MX
	srvRecords := map[string][]model.SRV{}
	mxName := ""
	for _, rec := range plan {
		switch rec.Type {
		case model.DNSTypeTXT:
			txt[rec.Name] = append(txt[rec.Name], rec.Value)
		case model.DNSTypeCNAME:
			f.resolver.SetCNAME(rec.Name, rec.Value)
		case model.DNSTypeMX:
			mxRecords = append(mxRecords, model.MX{Host: rec.Value, Preference: rec.Priority})
			mxName = rec.Name
		case model.DNSTypeSRV:
			weight, port, target, err := model.ParseSRVValue(rec.Value)
			require.NoError(f.t, err)
			srvRecords[rec.Name] = append(srvRecords[rec.Name], model.SRV{Target: target, Priority: rec.Priority, Weight: weight, Port: port})
		}
	}
	for name, records := range srvRecords {
		f.resolver.SetSRV(name, records...)
	}
	for name, values := range txt {
		f.resolver.SetTXT(name, values...)
	}
	f.resolver.SetMX(mxName, mxRecords...)
	f.resolver.SetTXT("spf.concord.example", "v=spf1 ip4:203.0.113.0/24 -all")
}

func find(t *testing.T, plan []model.DNSRecord, purpose model.DNSRecordPurpose, typ model.DNSRecordType) model.DNSRecord {
	t.Helper()
	for _, r := range plan {
		if r.Purpose == purpose && r.Type == typ {
			return r
		}
	}
	t.Fatalf("no %s %s record", purpose, typ)
	return model.DNSRecord{}
}

func checkOf(t *testing.T, checks []model.DNSCheck, purpose model.DNSRecordPurpose, typ model.DNSRecordType) model.DNSCheck {
	t.Helper()
	for i := range checks {
		if checks[i].Record.Purpose == purpose && checks[i].Record.Type == typ {
			return checks[i]
		}
	}
	t.Fatalf("no %s %s check", purpose, typ)
	return model.DNSCheck{}
}

type failingKeys struct{}

func (failingKeys) Encrypt(context.Context, []byte, []byte) ([]byte, error) {
	return nil, model.ErrUnavailable
}

func (failingKeys) Decrypt(context.Context, []byte, []byte) ([]byte, error) {
	return nil, model.ErrUnavailable
}

type failingIDs struct{}

func (failingIDs) NewUUID() (model.UUID, error) { return model.NilUUID, errors.New("no entropy") }

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

// splitKey rewrites a DKIM value with p= split by spaces, as DNS consoles do.
func splitKey(v string) string {
	i := strings.Index(v, "p=")
	p := v[i+2:]
	return v[:i+2] + p[:10] + " " + p[10:]
}

func pubB64(k []byte) string { return base64.StdEncoding.EncodeToString(k) }

// uuid returns a fresh UUID.
func (f *fixture) uuid() model.UUID {
	f.t.Helper()
	u, err := f.ids.NewUUID()
	require.NoError(f.t, err)
	return u
}
