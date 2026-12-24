package credential

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// cheap are fast Argon2id parameters for tests.
var cheap = Params{Memory: 64, Time: 1, Threads: 1}

// countingHasher counts verifications, to observe the equal-work path.
type countingHasher struct {
	hasher
	verifies atomic.Int64
	hashes   atomic.Int64
}

func (c *countingHasher) hash(secret []byte) (string, error) {
	c.hashes.Add(1)
	return c.hasher.hash(secret)
}

func (c *countingHasher) verify(encoded string, secret []byte) (bool, error) {
	c.verifies.Add(1)
	return c.hasher.verify(encoded, secret)
}

type fixture struct {
	t      *testing.T
	mem    *memory.Store
	stores ports.Stores
	clock  *clock.Manual
	ids    *idgen.Generator
	svc    *Service
	hasher *countingHasher
	orgA   model.OrgID
	orgB   model.OrgID
	domA   model.Domain
	domA2  model.Domain
	domB   model.Domain
	adminA model.Principal
	adminB model.Principal
}

type fixtureOpt func(*Deps)

func withoutKeys() fixtureOpt { return func(d *Deps) { d.Keys = nil } }

func withStore(wrap func(ports.CredentialStore) ports.CredentialStore) fixtureOpt {
	return func(d *Deps) { d.Credentials = wrap(d.Credentials) }
}

func withOrganizations(wrap func(ports.OrganizationStore) ports.OrganizationStore) fixtureOpt {
	return func(d *Deps) { d.Organizations = wrap(d.Organizations) }
}

func withConfig(c Config) fixtureOpt { return func(d *Deps) { d.Config = c } }

func newFixture(t *testing.T, opts ...fixtureOpt) *fixture {
	t.Helper()
	memoryStore := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	keys, err := keysmemory.New(nil)
	require.NoError(t, err)
	deps := Deps{
		Credentials:   memoryStore.Stores().Credentials,
		Organizations: memoryStore.Stores().Organizations,
		Domains:       memoryStore.Stores().Domains,
		Idempotency:   memoryStore.Stores().Idempotency,
		Tx:            memoryStore,
		Keys:          keys,
		IDs:           ids,
		Clock:         clk,
		Audit:         audit.NewRecorder(ids, clk),
		Logger:        slog.New(slog.DiscardHandler),
		Config:        Config{Argon2: cheap},
	}
	for _, o := range opts {
		o(&deps)
	}
	svc, err := New(deps)
	require.NoError(t, err)
	ch := &countingHasher{hasher: svc.h}
	svc.h = ch
	f := &fixture{t: t, mem: memoryStore, stores: memoryStore.Stores(), clock: clk, ids: ids, svc: svc, hasher: ch}
	f.orgA = f.newOrg("acme")
	f.orgB = f.newOrg("globex")
	f.domA = f.newDomain(f.orgA, "acme.test")
	f.domA2 = f.newDomain(f.orgA, "mail.acme.test")
	f.domB = f.newDomain(f.orgB, "globex.test")
	f.adminA = f.issue(f.orgA, model.CredentialLive, model.AllScopes()).Credential.Principal()
	f.adminB = f.issue(f.orgB, model.CredentialLive, model.AllScopes()).Credential.Principal()
	return f
}

func (f *fixture) uuid() model.UUID {
	u, err := f.ids.NewUUID()
	require.NoError(f.t, err)
	return u
}

func (f *fixture) newOrg(slug string) model.OrgID {
	id := model.NewOrgID(f.uuid())
	require.NoError(f.t, f.stores.Organizations.CreateOrganization(f.t.Context(), model.Organization{
		ID: id, Slug: slug, Name: slug, TrustTier: model.TrustProbation, CreatedAt: epoch,
	}))
	return id
}

func (f *fixture) newDomain(org model.OrgID, name string) model.Domain {
	d := model.Domain{
		ID: model.NewDomainID(f.uuid()), OrgID: org, Name: name, Status: model.DomainActive,
		VerifyToken: "tok", DKIMSelector: "c202612", CreatedAt: epoch,
	}
	require.NoError(f.t, f.stores.Domains.CreateDomain(f.t.Context(), org, d))
	return d
}

// issue creates a credential through the platform path.
func (f *fixture) issue(org model.OrgID, kind model.CredentialKind, scopes []model.Scope) Created {
	var c Created
	err := f.mem.InTenantTx(f.t.Context(), org, func(ctx context.Context, tx ports.Stores) error {
		cred, key, err := f.svc.Issue(ctx, tx, org, IssueInput{Name: "seed", Kind: kind, Scopes: scopes})
		c = Created{Credential: cred, Secret: key.Reveal()}
		return err
	})
	require.NoError(f.t, err)
	return c
}

// create creates a credential as p.
func (f *fixture) create(p model.Principal, in CreateInput) Created {
	if in.Name == "" {
		in.Name = "test key"
	}
	if in.Kind == "" {
		in.Kind = model.CredentialLive
	}
	c, err := f.svc.Create(f.t.Context(), p, in)
	require.NoError(f.t, err)
	return c
}

func (f *fixture) auditActions(org model.OrgID) []string {
	page, err := f.stores.Audit.ListAudit(f.t.Context(), org, model.AuditFilter{}, model.PageRequest{Size: model.MaxPageSize})
	require.NoError(f.t, err)
	out := make([]string, 0, len(page.Items))
	for i := range page.Items {
		out = append(out, page.Items[i].Action)
	}
	return out
}

// otherKind rewrites the kind segment of a full key.
func otherKind(key, from, to string) string {
	return strings.Replace(key, "concord_"+from+"_", "concord_"+to+"_", 1)
}
