package tenancy_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/tenancy"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

var (
	keysOnce sync.Once
	keyPairs []domain.KeyPair
	errKeys  error
)

func testKeys() ([]domain.KeyPair, error) {
	keysOnce.Do(func() { keyPairs, errKeys = domain.GenerateKeys() })
	out := make([]domain.KeyPair, len(keyPairs))
	for i, kp := range keyPairs {
		out[i] = domain.KeyPair{Algorithm: kp.Algorithm, PublicKey: bytes.Clone(kp.PublicKey), PrivateKey: bytes.Clone(kp.PrivateKey)}
	}
	return out, errKeys
}

type fixture struct {
	mem   *memory.Store
	deps  tenancy.Deps
	creds *credential.Service
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	store := memory.New()
	stores := store.Stores()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	rec := audit.NewRecorder(ids, clk)
	keyManager, err := keysmemory.New(nil)
	require.NoError(t, err)
	log := slog.New(slog.DiscardHandler)
	creds, err := credential.New(credential.Deps{
		Credentials: stores.Credentials, Organizations: stores.Organizations, Domains: stores.Domains, Idempotency: stores.Idempotency, Tx: store, Keys: keyManager,
		IDs: ids, Clock: clk, Audit: rec, Logger: log,
		Config: credential.Config{Argon2: credential.Params{Memory: 64, Time: 1, Threads: 1}},
	})
	require.NoError(t, err)
	doms, err := domain.New(domain.Deps{
		Credentials: domain.NoInvalidation{},
		Domains:     stores.Domains, Tx: store, Idempotency: stores.Idempotency, Keys: keyManager, IDs: ids, Clock: clk,
		Audit: rec, Logger: log, KeyGen: testKeys,
	})
	require.NoError(t, err)
	return fixture{mem: store, creds: creds, deps: tenancy.Deps{
		Organizations: stores.Organizations, Credentials: stores.Credentials, Domains: stores.Domains, Tx: store, IDs: ids,
		Clock: clk, Issuer: creds, Provisioner: doms, Audit: rec,
	}}
}

func TestBootstrap(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	res, err := tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "acme", Name: " Acme Inc. "})
	require.NoError(t, err)
	assert.False(t, res.Existing)
	assert.Equal(t, "acme", res.Organization.Slug)
	assert.Equal(t, "Acme Inc.", res.Organization.Name)
	assert.Equal(t, model.TrustProbation, res.Organization.TrustTier)
	assert.Equal(t, tenancy.DefaultDailySendQuota, res.Organization.DailySendQuota)
	assert.Nil(t, res.Domain)

	p, err := fixture.creds.Authenticate(ctx, res.Secret)
	require.NoError(t, err, "the returned secret authenticates")
	assert.Equal(t, res.Organization.ID, p.OrgID)
	assert.ElementsMatch(t, model.AllScopes(), p.Scopes)
	assert.Equal(t, model.CredentialLive, p.Kind)

	page, err := fixture.deps.Domains.ListDomains(ctx, res.Organization.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	events, err := fixture.mem.Stores().Audit.ListAudit(ctx, res.Organization.ID, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	actions := make([]string, 0, len(events.Items))
	for i := range events.Items {
		actions = append(actions, events.Items[i].Action)
		assert.Equal(t, model.ActorSystem, events.Items[i].ActorType)
	}
	assert.ElementsMatch(t, []string{credential.ActionCreate, tenancy.ActionBootstrap}, actions)

	_, err = tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "acme"})
	require.ErrorIs(t, err, model.ErrConflict, "slugs are unique")
}

func TestBootstrapDevSeed(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)
	in := tenancy.BootstrapInput{Slug: "dev", Key: &key, ActiveDomain: "Dev.Concord.Test", DailySendQuota: 50}
	res, err := tenancy.Bootstrap(ctx, fixture.deps, in)
	require.NoError(t, err)
	assert.Equal(t, key.Reveal(), res.Secret)
	assert.Equal(t, key.KeyID(), res.Credential.KeyID)
	assert.Equal(t, 50, res.Organization.DailySendQuota)
	require.NotNil(t, res.Domain)
	assert.Equal(t, "dev.concord.test", res.Domain.Name)
	assert.Equal(t, model.DomainActive, res.Domain.Status)
	assert.True(t, res.Domain.Status.CanSend())
	dkim, err := fixture.deps.Domains.ListDKIMKeys(ctx, res.Organization.ID, res.Domain.ID)
	require.NoError(t, err)
	assert.Len(t, dkim, 2)

	again, err := tenancy.Bootstrap(ctx, fixture.deps, in)
	require.NoError(t, err, "seeding is idempotent across restarts")
	assert.True(t, again.Existing)
	assert.Equal(t, res.Organization.ID, again.Organization.ID)
	assert.Equal(t, res.Credential.ID, again.Credential.ID)
	assert.Equal(t, res.Domain.ID, again.Domain.ID)

	in.ActiveDomain = "second.concord.test"
	more, err := tenancy.Bootstrap(ctx, fixture.deps, in)
	require.NoError(t, err)
	require.NotNil(t, more.Domain)
	assert.Equal(t, "second.concord.test", more.Domain.Name, "a new seed domain is added to the existing seed")

	in.ActiveDomain = ""
	plain, err := tenancy.Bootstrap(ctx, fixture.deps, in)
	require.NoError(t, err)
	assert.Nil(t, plain.Domain)

	in.Slug = "other"
	_, err = tenancy.Bootstrap(ctx, fixture.deps, in)
	require.ErrorIs(t, err, model.ErrConflict, "the seed key belongs to another slug")

	_, err = fixture.creds.Revoke(ctx, model.Principal{OrgID: res.Organization.ID, Scopes: model.AllScopes()}, string(res.Credential.ID), "")
	require.NoError(t, err)
	in.Slug = "dev"
	_, err = tenancy.Bootstrap(ctx, fixture.deps, in)
	require.ErrorIs(t, err, model.ErrConflict, "a revoked seed key is not reused")
}

func TestBootstrapDomainTakenRollsBack(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, err := tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "first", ActiveDomain: "taken.test"})
	require.NoError(t, err)
	res, err := tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "second", ActiveDomain: "taken.test"})
	require.ErrorIs(t, err, model.ErrConflict)
	assert.Empty(t, res.Secret)

	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)
	_, err = tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "third", Key: &key})
	require.NoError(t, err)
	_, err = tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "third", Key: &key, ActiveDomain: "taken.test"})
	require.ErrorIs(t, err, model.ErrConflict)
}

func TestBootstrapValidation(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	test, err := authn.Generate(authn.KindTest)
	require.NoError(t, err)
	noProvisioner := fixture.deps
	noProvisioner.Provisioner = nil
	tests := []struct {
		name string
		deps tenancy.Deps
		in   tenancy.BootstrapInput
	}{
		{"short slug", fixture.deps, tenancy.BootstrapInput{Slug: "ab"}},
		{"upper slug", fixture.deps, tenancy.BootstrapInput{Slug: "Acme"}},
		{"hyphen edge", fixture.deps, tenancy.BootstrapInput{Slug: "-acme"}},
		{"long name", fixture.deps, tenancy.BootstrapInput{Slug: "acme", Name: string(bytes.Repeat([]byte("x"), 101))}},
		{"control in name", fixture.deps, tenancy.BootstrapInput{Slug: "acme", Name: "a\nb"}},
		{"test key", fixture.deps, tenancy.BootstrapInput{Slug: "acme", Key: &test}},
		{"negative quota", fixture.deps, tenancy.BootstrapInput{Slug: "acme", DailySendQuota: -1}},
		{"bad domain", fixture.deps, tenancy.BootstrapInput{Slug: "acme", ActiveDomain: "co.uk"}},
		{"no provisioner", noProvisioner, tenancy.BootstrapInput{Slug: "acme", ActiveDomain: "acme.test"}},
		{"no deps", tenancy.Deps{}, tenancy.BootstrapInput{Slug: "acme"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := tenancy.Bootstrap(t.Context(), tt.deps, tt.in)
			require.Error(t, err)
		})
	}
	require.NoError(t, tenancy.ValidateSlug("acme-corp-2"))
}

type failingIDs struct{}

func (failingIDs) NewUUID() (model.UUID, error) { return model.NilUUID, errors.New("no entropy") }

type failingCreds struct {
	ports.CredentialStore
	byKeyErr, getErr, listErr error
}

func (s failingCreds) ListCredentials(ctx context.Context, orgID model.OrgID, includeRevoked bool, page model.PageRequest) (model.Page[model.Credential], error) {
	if s.listErr != nil {
		return model.Page[model.Credential]{}, s.listErr
	}
	return s.CredentialStore.ListCredentials(ctx, orgID, includeRevoked, page)
}

func (s failingCreds) GetCredentialByKeyID(ctx context.Context, keyID string) (model.Credential, error) {
	if s.byKeyErr != nil {
		return model.Credential{}, s.byKeyErr
	}
	return s.CredentialStore.GetCredentialByKeyID(ctx, keyID)
}

func (s failingCreds) GetCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID) (model.Credential, error) {
	if s.getErr != nil {
		return model.Credential{}, s.getErr
	}
	return s.CredentialStore.GetCredential(ctx, orgID, id)
}

type failingOrgs struct{ ports.OrganizationStore }

func (failingOrgs) GetOrganization(context.Context, model.OrgID) (model.Organization, error) {
	return model.Organization{}, model.ErrUnavailable
}

type failingDomains struct{ ports.DomainStore }

func (failingDomains) GetDomainByName(context.Context, model.OrgID, string) (model.Domain, error) {
	return model.Domain{}, model.ErrUnavailable
}

type failingIssuer struct{ tenancy.CredentialIssuer }

func (failingIssuer) Issue(context.Context, ports.Stores, model.OrgID, credential.IssueInput) (model.Credential, authn.Key, error) {
	return model.Credential{}, authn.Key{}, model.ErrUnavailable
}

func TestBootstrapFailures(t *testing.T) {
	t.Parallel()
	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)

	fixture := newFixture(t)
	deps := fixture.deps
	deps.IDs = failingIDs{}
	_, err = tenancy.Bootstrap(t.Context(), deps, tenancy.BootstrapInput{Slug: "acme"})
	require.ErrorContains(t, err, "new id")

	deps = fixture.deps
	deps.Issuer = failingIssuer{fixture.creds}
	_, err = tenancy.Bootstrap(t.Context(), deps, tenancy.BootstrapInput{Slug: "acme"})
	require.ErrorIs(t, err, model.ErrUnavailable)

	deps = fixture.deps
	deps.Credentials = failingCreds{CredentialStore: deps.Credentials, byKeyErr: model.ErrUnavailable}
	_, err = tenancy.Bootstrap(t.Context(), deps, tenancy.BootstrapInput{Slug: "acme", Key: &key})
	require.ErrorIs(t, err, model.ErrUnavailable)

	// Seed once, then fail each lookup of the reuse path.
	_, err = tenancy.Bootstrap(t.Context(), fixture.deps, tenancy.BootstrapInput{Slug: "seeded", Key: &key})
	require.NoError(t, err)
	deps = fixture.deps
	deps.Organizations = failingOrgs{deps.Organizations}
	_, err = tenancy.Bootstrap(t.Context(), deps, tenancy.BootstrapInput{Slug: "seeded", Key: &key})
	require.ErrorIs(t, err, model.ErrUnavailable)
	deps = fixture.deps
	deps.Credentials = failingCreds{CredentialStore: deps.Credentials, getErr: model.ErrUnavailable}
	_, err = tenancy.Bootstrap(t.Context(), deps, tenancy.BootstrapInput{Slug: "seeded", Key: &key})
	require.ErrorIs(t, err, model.ErrUnavailable)
	deps = fixture.deps
	deps.Domains = failingDomains{deps.Domains}
	_, err = tenancy.Bootstrap(t.Context(), deps, tenancy.BootstrapInput{Slug: "seeded", Key: &key, ActiveDomain: "acme.test"})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

// TestBootstrapFailsBeforeCreatingOrganization checks that the errors a
// retry would hit again are reported before the organization exists, so the
// slug stays free.
func TestBootstrapFailsBeforeCreatingOrganization(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	noKeys, err := domain.New(domain.Deps{
		Credentials: domain.NoInvalidation{},
		Domains:     fixture.mem.Stores().Domains, Tx: fixture.mem, Idempotency: fixture.mem.Stores().Idempotency, IDs: fixture.deps.IDs,
		Clock: fixture.deps.Clock, Audit: fixture.deps.Audit, Logger: slog.New(slog.DiscardHandler), KeyGen: testKeys,
	})
	require.NoError(t, err)
	unconfigured := fixture.deps
	unconfigured.Provisioner = noKeys
	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)

	tests := []struct {
		name string
		deps tenancy.Deps
		in   tenancy.BootstrapInput
		want error
	}{
		{"no key manager", unconfigured, tenancy.BootstrapInput{Slug: "dev", Key: &key, ActiveDomain: "dev.test"}, model.ErrUnavailable},
		{"platform domain", fixture.deps, tenancy.BootstrapInput{Slug: "dev", Key: &key, ActiveDomain: "mail.concord.example"}, model.ErrInvalid},
	}
	for _, tt := range tests {
		_, err := tenancy.Bootstrap(t.Context(), tt.deps, tt.in)
		require.ErrorIs(t, err, tt.want, tt.name)
	}
	res, err := tenancy.Bootstrap(t.Context(), fixture.deps, tenancy.BootstrapInput{Slug: "dev", Key: &key, ActiveDomain: "dev.test"})
	require.NoError(t, err, "the slug is still free")
	require.NotNil(t, res.Domain)
}

// TestBootstrapRetriesAFailedSeed checks that a seed whose transaction failed
// after the organization was stored can be retried with the same key and
// slug, and that the left-behind organization is never adopted under another
// slug.
func TestBootstrapRetriesAFailedSeed(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, err := tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "owner", ActiveDomain: "taken.test"})
	require.NoError(t, err)
	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)

	_, err = tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "dev", Key: &key, ActiveDomain: "taken.test"})
	require.ErrorIs(t, err, model.ErrConflict, "the domain belongs to another organization")
	_, err = tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "other", Key: &key})
	require.ErrorIs(t, err, model.ErrConflict, "the left-behind organization keeps its slug")

	d := fixture.deps
	d.Organizations = failingOrgs{d.Organizations}
	_, err = tenancy.Bootstrap(ctx, d, tenancy.BootstrapInput{Slug: "dev", Key: &key})
	require.ErrorIs(t, err, model.ErrUnavailable)
	d = fixture.deps
	d.Credentials = failingCreds{CredentialStore: d.Credentials, listErr: model.ErrUnavailable}
	_, err = tenancy.Bootstrap(ctx, d, tenancy.BootstrapInput{Slug: "dev", Key: &key})
	require.ErrorIs(t, err, model.ErrUnavailable)

	res, err := tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "dev", Key: &key, ActiveDomain: "dev.test"})
	require.NoError(t, err, "the retry adopts the organization")
	assert.False(t, res.Existing)
	assert.Equal(t, "dev", res.Organization.Slug)
	require.NotNil(t, res.Domain)
	p, err := fixture.creds.Authenticate(ctx, res.Secret)
	require.NoError(t, err)
	assert.Equal(t, res.Organization.ID, p.OrgID)

	again, err := tenancy.Bootstrap(ctx, fixture.deps, tenancy.BootstrapInput{Slug: "dev", Key: &key, ActiveDomain: "dev.test"})
	require.NoError(t, err)
	assert.True(t, again.Existing)
	assert.Equal(t, res.Organization.ID, again.Organization.ID)
}
