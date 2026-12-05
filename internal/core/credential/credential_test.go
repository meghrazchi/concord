package credential

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func prefixOf(c model.Credential) string { return authn.Prefix(authn.Kind(c.Kind), c.KeyID) }

func TestAuthenticate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx", "dns:read"}})
	assert.True(t, strings.HasPrefix(c.Secret, prefixOf(c.Credential)+"_"))
	assert.NotContains(t, c.Credential.SecretHash, c.Secret[len(prefixOf(c.Credential))+1:])

	p, err := f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	assert.Equal(t, f.orgA, p.OrgID)
	assert.Equal(t, c.Credential.ID, p.CredentialID)
	assert.Equal(t, model.CredentialLive, p.Kind)
	assert.Equal(t, []model.Scope{model.ScopeSendTx, model.ScopeDNSRead}, p.Scopes)

	other, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)
	wrongSecret := prefixOf(c.Credential) + other.Reveal()[len(other.Prefix()):]

	tests := []struct {
		name string
		key  string
	}{
		{"malformed", "concord_live_nope"},
		{"empty", ""},
		{"wrong secret", wrongSecret},
		{"unknown key id", other.Reveal()},
		{"kind mismatch", otherKind(c.Secret, "live", "test")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := f.svc.Authenticate(t.Context(), tt.key)
			require.ErrorIs(t, err, model.ErrUnauthenticated)
		})
	}
}

func TestAuthenticateUnknownKeyDoesEqualWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	unknown, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)
	before := f.hasher.verifies.Load()
	_, err = f.svc.Authenticate(t.Context(), unknown.Reveal())
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	assert.Equal(t, before+1, f.hasher.verifies.Load(), "an unknown key id verifies against the dummy hash")

	before = f.hasher.verifies.Load()
	_, err = f.svc.Authenticate(t.Context(), "concord_live_short")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	assert.Equal(t, before, f.hasher.verifies.Load(), "malformed keys are rejected by format alone")
}

func TestAuthenticateRevoked(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})
	_, err := f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	_, err = f.svc.Revoke(ctx, f.adminA, string(c.Credential.ID), "")
	require.NoError(t, err)
	_, err = f.svc.Authenticate(ctx, c.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "revocation in this process takes effect at once")
}

func TestAuthenticateCache(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})
	_, err := f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	before := f.hasher.verifies.Load()
	p, err := f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	assert.Equal(t, before, f.hasher.verifies.Load(), "a cached key is not verified again")
	p.Scopes[0] = model.ScopeCredentialWrite
	p2, err := f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	assert.Equal(t, []model.Scope{model.ScopeSendTx}, p2.Scopes, "cached principals are copies")

	// Revoked by another process: still cached until the TTL ends.
	_, err = f.stores.Credentials.RevokeCredential(ctx, f.orgA, c.Credential.ID, f.clock.Now())
	require.NoError(t, err)
	_, err = f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	f.clock.Advance(DefaultCacheTTL)
	_, err = f.svc.Authenticate(ctx, c.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the revocation is seen once the cache entry expires")
}

func TestAuthenticateCacheDisabled(t *testing.T) {
	t.Parallel()
	f := newFixture(t, withConfig(Config{Argon2: cheap, CacheTTL: -1}))
	c := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})
	for range 2 {
		before := f.hasher.verifies.Load()
		_, err := f.svc.Authenticate(t.Context(), c.Secret)
		require.NoError(t, err)
		assert.Equal(t, before+1, f.hasher.verifies.Load())
	}
}

func TestTouch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})
	lastUsed := func() time.Time {
		got, err := f.stores.Credentials.GetCredential(ctx, f.orgA, c.Credential.ID)
		require.NoError(t, err)
		return got.LastUsedAt
	}
	assert.True(t, lastUsed().IsZero())
	_, err := f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	assert.Equal(t, epoch, lastUsed())

	f.clock.Advance(40 * time.Second)
	f.clock.Advance(40 * time.Second) // cache expired, touch interval passed
	_, err = f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	assert.Equal(t, epoch.Add(80*time.Second), lastUsed())

	f.clock.Advance(10 * time.Second)
	_, err = f.svc.Authenticate(ctx, c.Secret)
	require.NoError(t, err)
	assert.Equal(t, epoch.Add(80*time.Second), lastUsed(), "at most one touch per minute")
}

type failingCreds struct {
	ports.CredentialStore
	lookupErr error
	touchErr  error
	hash      string
}

func (s failingCreds) GetCredentialByKeyID(ctx context.Context, keyID string) (model.Credential, error) {
	if s.lookupErr != nil {
		return model.Credential{}, s.lookupErr
	}
	c, err := s.CredentialStore.GetCredentialByKeyID(ctx, keyID)
	if s.hash != "" {
		c.SecretHash = s.hash
	}
	return c, err
}

func (s failingCreds) TouchCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID, at time.Time) error {
	if s.touchErr != nil {
		return s.touchErr
	}
	return s.CredentialStore.TouchCredential(ctx, orgID, id, at)
}

func TestAuthenticateStoreFailures(t *testing.T) {
	t.Parallel()
	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)

	f := newFixture(t, withStore(func(s ports.CredentialStore) ports.CredentialStore {
		return failingCreds{CredentialStore: s, lookupErr: errors.New("db down")}
	}))
	_, err = f.svc.Authenticate(t.Context(), key.Reveal())
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.NotContains(t, err.Error(), "db down")

	f = newFixture(t, withStore(func(s ports.CredentialStore) ports.CredentialStore {
		return failingCreds{CredentialStore: s, hash: "$argon2id$garbage"}
	}))
	c := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})
	_, err = f.svc.Authenticate(t.Context(), c.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a malformed stored hash fails closed")

	f = newFixture(t, withStore(func(s ports.CredentialStore) ports.CredentialStore {
		return failingCreds{CredentialStore: s, touchErr: errors.New("db down")}
	}))
	c = f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})
	_, err = f.svc.Authenticate(t.Context(), c.Secret)
	require.NoError(t, err, "a failed touch does not fail authentication")
}

func TestCreate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c := f.create(f.adminA, CreateInput{
		Name: "  Billing  ", Kind: model.CredentialSMTP, Scopes: []string{"send:tx", "send:tx"},
		DomainID: string(f.domA.ID), AllowedFrom: "Billing@ACME.test",
	})
	got := c.Credential
	assert.Equal(t, "Billing", got.Name)
	assert.Equal(t, model.CredentialSMTP, got.Kind)
	assert.Equal(t, []model.Scope{model.ScopeSendTx}, got.Scopes)
	assert.Equal(t, f.domA.ID, got.DomainID)
	assert.Equal(t, "Billing@acme.test", got.AllowedFrom)
	assert.Equal(t, epoch, got.CreatedAt)
	assert.True(t, strings.HasPrefix(c.Secret, "concord_smtp_"))
	assert.True(t, strings.HasPrefix(got.SecretHash, "$argon2id$v=19$m=64,t=1,p=1$"))
	stored, err := f.stores.Credentials.GetCredential(ctx, f.orgA, got.ID)
	require.NoError(t, err)
	assert.Equal(t, got.SecretHash, stored.SecretHash)
	assert.Contains(t, f.auditActions(f.orgA), ActionCreate)

	// allowed_from on any domain of the organization without a binding.
	c = f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}, AllowedFrom: "a@mail.acme.test"})
	assert.Equal(t, "a@mail.acme.test", c.Credential.AllowedFrom)
	assert.Empty(t, c.Credential.DomainID)
}

func TestCreateInheritsBindings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	bound := f.create(f.adminA, CreateInput{
		Scopes: []string{"send:tx", "credential:write"}, DomainID: string(f.domA.ID), AllowedFrom: "ops@acme.test",
	})
	p := bound.Credential.Principal()
	child := f.create(p, CreateInput{Scopes: []string{"send:tx"}})
	assert.Equal(t, f.domA.ID, child.Credential.DomainID, "a bound caller passes its binding on")
	assert.Equal(t, "ops@acme.test", child.Credential.AllowedFrom)
	child = f.create(p, CreateInput{Scopes: []string{"send:tx"}, DomainID: string(f.domA.ID), AllowedFrom: "OPS@acme.test"})
	assert.Equal(t, "ops@acme.test", child.Credential.AllowedFrom)
}

func TestCreateRejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	bound := f.create(f.adminA, CreateInput{
		Scopes: []string{"send:tx", "credential:write"}, DomainID: string(f.domA.ID), AllowedFrom: "ops@acme.test",
	}).Credential.Principal()
	unboundRestricted := f.create(f.adminA, CreateInput{
		Scopes: []string{"send:tx", "credential:write"}, AllowedFrom: "ops@acme.test",
	}).Credential.Principal()
	sandbox := f.create(f.adminA, CreateInput{Kind: model.CredentialTest, Scopes: []string{"send:tx", "credential:write"}}).Credential.Principal()
	limited := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx", "credential:write"}}).Credential.Principal()
	noWrite := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}}).Credential.Principal()

	tests := []struct {
		name    string
		p       model.Principal
		in      CreateInput
		wantErr error
		field   string
	}{
		{"no principal", model.Principal{}, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}}, model.ErrUnauthenticated, ""},
		{"no credential:write", noWrite, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}}, model.ErrPermissionDenied, ""},
		{"empty name", f.adminA, CreateInput{Name: "  ", Kind: "live", Scopes: []string{"send:tx"}}, model.ErrInvalid, "name"},
		{"long name", f.adminA, CreateInput{Name: strings.Repeat("é", 101), Kind: "live", Scopes: []string{"send:tx"}}, model.ErrInvalid, "name"},
		{"invalid utf8 name", f.adminA, CreateInput{Name: "a\xffb", Kind: "live", Scopes: []string{"send:tx"}}, model.ErrInvalid, "name"},
		{"control in name", f.adminA, CreateInput{Name: "a\x07b", Kind: "live", Scopes: []string{"send:tx"}}, model.ErrInvalid, "name"},
		{"unknown kind", f.adminA, CreateInput{Name: "k", Kind: "root", Scopes: []string{"send:tx"}}, model.ErrInvalid, "kind"},
		{"unknown scope", f.adminA, CreateInput{Name: "k", Kind: "live", Scopes: []string{"admin"}}, model.ErrInvalid, "scopes"},
		{"no scopes", f.adminA, CreateInput{Name: "k", Kind: "live"}, model.ErrInvalid, "scopes"},
		{"escalation", limited, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx", "dns:write"}}, model.ErrPermissionDenied, ""},
		{"sandbox creates live", sandbox, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}}, model.ErrPermissionDenied, ""},
		{"smtp with dns", f.adminA, CreateInput{Name: "k", Kind: "smtp", Scopes: []string{"send:tx", "dns:read"}}, model.ErrInvalid, "scopes"},
		{"mcp with credential:write", f.adminA, CreateInput{Name: "k", Kind: "mcp", Scopes: []string{"credential:write"}}, model.ErrInvalid, "scopes"},
		{"malformed domain id", f.adminA, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, DomainID: "dom_x"}, model.ErrInvalid, "domain_id"},
		{"other tenant's domain", f.adminA, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, DomainID: string(f.domB.ID)}, model.ErrNotFound, ""},
		{"bound caller rebinding", bound, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, DomainID: string(f.domA2.ID)}, model.ErrPermissionDenied, ""},
		{"restricted caller widening", unboundRestricted, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, AllowedFrom: "ceo@acme.test"}, model.ErrPermissionDenied, ""},
		{"allowed_from malformed", f.adminA, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, AllowedFrom: "Ops <ops@acme.test>"}, model.ErrInvalid, "allowed_from"},
		{"allowed_from foreign domain", f.adminA, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, AllowedFrom: "ops@globex.test"}, model.ErrInvalid, "allowed_from"},
		{"allowed_from off the binding", f.adminA, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, DomainID: string(f.domA.ID), AllowedFrom: "ops@mail.acme.test"}, model.ErrInvalid, "allowed_from"},
		{"bad idempotency key", f.adminA, CreateInput{Name: "k", Kind: "live", Scopes: []string{"send:tx"}, IdempotencyKey: "a b"}, model.ErrInvalid, "idempotency_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := f.svc.Create(t.Context(), tt.p, tt.in)
			require.ErrorIs(t, err, tt.wantErr)
			if tt.field != "" {
				var ve *model.ValidationError
				require.ErrorAs(t, err, &ve)
				assert.Equal(t, tt.field, ve.Field)
			}
		})
	}
}

func TestCreateIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	in := CreateInput{Name: "k", Kind: model.CredentialLive, Scopes: []string{"send:tx"}, IdempotencyKey: "create-1"}
	first, err := f.svc.Create(ctx, f.adminA, in)
	require.NoError(t, err)
	again, err := f.svc.Create(ctx, f.adminA, in)
	require.NoError(t, err)
	assert.Equal(t, first.Credential.ID, again.Credential.ID)
	assert.Equal(t, first.Secret, again.Secret, "a replay returns the same key")

	// Another admin of the same organization never receives the secret.
	otherAdmin := f.issue(f.orgA, model.CredentialLive, model.AllScopes()).Credential.Principal()
	_, err = f.svc.Create(ctx, otherAdmin, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)

	in.Name = "other"
	_, err = f.svc.Create(ctx, f.adminA, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)

	page, err := f.svc.List(ctx, f.adminA, false, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 3, "two admins plus one created key")
}

func TestCreateReplayWithoutKeyManager(t *testing.T) {
	t.Parallel()
	f := newFixture(t, withoutKeys())
	in := CreateInput{Name: "k", Kind: model.CredentialLive, Scopes: []string{"send:tx"}, IdempotencyKey: "create-1"}
	_, err := f.svc.Create(t.Context(), f.adminA, in)
	require.NoError(t, err)
	_, err = f.svc.Create(t.Context(), f.adminA, in)
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, reason.AlreadyExists, rej.Reason)
}

type brokenKeys struct{ encErr, decErr error }

func (b brokenKeys) Encrypt(context.Context, []byte, []byte) ([]byte, error) {
	if b.encErr != nil {
		return nil, b.encErr
	}
	return []byte("sealed"), nil
}

func (b brokenKeys) Decrypt(context.Context, []byte, []byte) ([]byte, error) { return nil, b.decErr }

func TestCreateReplayFailures(t *testing.T) {
	t.Parallel()
	in := CreateInput{Name: "k", Kind: model.CredentialLive, Scopes: []string{"send:tx"}, IdempotencyKey: "create-1"}

	f := newFixture(t, func(d *Deps) { d.Keys = brokenKeys{encErr: model.ErrUnavailable} })
	_, err := f.svc.Create(t.Context(), f.adminA, in)
	require.ErrorIs(t, err, model.ErrUnavailable)

	f = newFixture(t, func(d *Deps) { d.Keys = brokenKeys{decErr: model.ErrInvalid} })
	_, err = f.svc.Create(t.Context(), f.adminA, in)
	require.NoError(t, err)
	_, err = f.svc.Create(t.Context(), f.adminA, in)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestRevoke(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})
	got, err := f.svc.Revoke(ctx, f.adminA, string(c.Credential.ID), "revoke-1")
	require.NoError(t, err)
	assert.Equal(t, epoch, got.RevokedAt)
	assert.Contains(t, f.auditActions(f.orgA), ActionRevoke)

	f.clock.Advance(time.Hour)
	again, err := f.svc.Revoke(ctx, f.adminA, string(c.Credential.ID), "")
	require.NoError(t, err)
	assert.Equal(t, epoch, again.RevokedAt, "revoking twice keeps the first time")

	active, err := f.svc.List(ctx, f.adminA, false, model.PageRequest{})
	require.NoError(t, err)
	all, err := f.svc.List(ctx, f.adminA, true, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, active.Items, 1)
	assert.Len(t, all.Items, 2)
}

func TestRevokeRejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	target := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx", "dns:write"}}).Credential
	bound := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx", "dns:write", "credential:write"}, DomainID: string(f.domA.ID)}).Credential.Principal()
	weak := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx", "credential:write"}}).Credential.Principal()
	noWrite := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}}).Credential.Principal()

	tests := []struct {
		name    string
		p       model.Principal
		id      string
		key     string
		wantErr error
	}{
		{"no principal", model.Principal{}, string(target.ID), "", model.ErrUnauthenticated},
		{"no scope", noWrite, string(target.ID), "", model.ErrPermissionDenied},
		{"malformed id", f.adminA, "key_bad", "", model.ErrInvalid},
		{"bad idempotency key", f.adminA, string(target.ID), "a b", model.ErrInvalid},
		{"other tenant", f.adminB, string(target.ID), "", model.ErrNotFound},
		{"outside the binding", bound, string(target.ID), "", model.ErrNotFound},
		{"more powerful target", weak, string(target.ID), "", model.ErrPermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := f.svc.Revoke(t.Context(), tt.p, tt.id, tt.key)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
	got, err := f.stores.Credentials.GetCredential(t.Context(), f.orgA, target.ID)
	require.NoError(t, err)
	assert.False(t, got.Revoked())
}

func TestList(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	bound := f.create(f.adminA, CreateInput{Scopes: []string{"send:tx", "credential:write"}, DomainID: string(f.domA.ID)})
	f.create(f.adminA, CreateInput{Scopes: []string{"send:tx"}})

	page, err := f.svc.List(ctx, f.adminA, false, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 3)
	page, err = f.svc.List(ctx, bound.Credential.Principal(), false, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1, "a bound caller only sees keys of its domain")
	assert.Equal(t, bound.Credential.ID, page.Items[0].ID)
	page, err = f.svc.List(ctx, f.adminB, false, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1, "organizations never see each other's keys")

	_, err = f.svc.List(ctx, model.Principal{OrgID: f.orgA}, false, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = f.svc.List(ctx, f.adminA, false, model.PageRequest{Cursor: "!!"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestIssue(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	preset, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)
	run := func(in IssueInput) (model.Credential, authn.Key, error) {
		var (
			cred model.Credential
			key  authn.Key
		)
		err := f.mem.InTenantTx(ctx, f.orgA, func(ctx context.Context, tx ports.Stores) error {
			var err error
			cred, key, err = f.svc.Issue(ctx, tx, f.orgA, in)
			return err
		})
		return cred, key, err
	}
	cred, key, err := run(IssueInput{Name: "seed", Kind: model.CredentialLive, Scopes: model.AllScopes(), Key: &preset})
	require.NoError(t, err)
	assert.Equal(t, preset.KeyID(), cred.KeyID)
	assert.Equal(t, preset.Reveal(), key.Reveal())
	p, err := f.svc.Authenticate(ctx, preset.Reveal())
	require.NoError(t, err)
	assert.Equal(t, cred.ID, p.CredentialID)

	_, _, err = run(IssueInput{Name: "", Kind: model.CredentialLive})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = run(IssueInput{Name: "x", Kind: "root"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = run(IssueInput{Name: "x", Kind: model.CredentialTest, Key: &preset})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = run(IssueInput{Name: "x", Kind: model.CredentialLive, Key: &preset})
	require.ErrorIs(t, err, model.ErrConflict, "key ids are unique")
}

type failingIDs struct{}

func (failingIDs) NewUUID() (model.UUID, error) { return model.NilUUID, errors.New("no entropy") }

func TestIssueFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.svc.ids = failingIDs{}
	_, err := f.svc.Create(t.Context(), f.adminA, CreateInput{Name: "k", Kind: model.CredentialLive, Scopes: []string{"send:tx"}})
	require.ErrorContains(t, err, "new id")

	f = newFixture(t)
	f.svc.h = &countingHasher{hasher: argonHasher{params: Params{}}}
	_, err = f.svc.Create(t.Context(), f.adminA, CreateInput{Name: "k", Kind: model.CredentialLive, Scopes: []string{"send:tx"}})
	require.ErrorContains(t, err, "invalid argon2id parameters")
}

func TestNew(t *testing.T) {
	t.Parallel()
	_, err := New(Deps{})
	require.Error(t, err)

	cfg := Config{}.withDefaults()
	assert.Equal(t, DefaultParams, cfg.Argon2)
	assert.Equal(t, DefaultCacheTTL, cfg.CacheTTL)
	assert.Equal(t, DefaultCacheSize, cfg.CacheSize)
	assert.Equal(t, DefaultTouchInterval, cfg.TouchInterval)

	f := newFixture(t)
	d := Deps{
		Credentials: f.stores.Credentials, Domains: f.stores.Domains, Idempotency: f.stores.Idempotency,
		Tx: f.mem, IDs: f.ids, Clock: f.clock, Audit: f.svc.audit, Logger: f.svc.log,
		Config: Config{Argon2: Params{Memory: 1, Time: 1, Threads: 1}},
	}
	_, err = New(d)
	require.Error(t, err, "invalid parameters fail at construction")
}
