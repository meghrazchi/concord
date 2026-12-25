package identity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// fakeProvider vouches for claims and remembers what it was asked.
type fakeProvider struct {
	claims   ports.OIDCClaims
	request  ports.OIDCAuthRequest
	client   ports.OIDCClient
	verifier string
	err      error
}

func (p *fakeProvider) AuthorizationURL(_ context.Context, client ports.OIDCClient, request ports.OIDCAuthRequest) (string, error) {
	p.client, p.request = client, request
	return client.Issuer + "/authorize", p.err
}

func (p *fakeProvider) Exchange(_ context.Context, _ ports.OIDCClient, _, verifier string) (ports.OIDCClaims, error) {
	p.verifier = verifier
	claims := p.claims
	if claims.Nonce == "" {
		claims.Nonce = p.request.Nonce
	}
	return claims, p.err
}

type ssoWorld struct {
	*guarded
	idp *fakeProvider
}

var ssoInput = SSOInput{
	Issuer: "https://idp.example", ClientID: "concord", ClientSecret: "s3cret", EmailDomain: "corp.example",
	DefaultRole: model.RoleDeveloper, Enabled: true,
}

// newSSOWorld has an organization with a verified domain corp.example.
func newSSOWorld(t *testing.T) *ssoWorld {
	t.Helper()
	guard := newGuarded(t)
	idp := &fakeProvider{claims: ports.OIDCClaims{Subject: "s-1", Email: "Dev@Corp.example"}}
	guard.svc = guard.with(t, func(d *Deps) { d.Access, d.OIDC = guard.rules, idp })
	require.NoError(t, guard.mem.InTenantTx(t.Context(), guard.org, func(ctx context.Context, tx ports.Stores) error {
		id, err := guard.deps.IDs.NewUUID()
		require.NoError(t, err)
		return tx.Domains.CreateDomain(ctx, guard.org, model.Domain{
			ID: model.NewDomainID(id), OrgID: guard.org, Name: "corp.example", Status: model.DomainActive, CreatedAt: epoch,
		})
	}))
	return &ssoWorld{guarded: guard, idp: idp}
}

func (world *ssoWorld) configure(t *testing.T, in SSOInput) {
	t.Helper()
	_, err := world.svc.PutSSOConfig(t.Context(), world.c, world.owner, world.org, in)
	require.NoError(t, err)
}

// signIn runs one sign-in through the provider.
func (world *ssoWorld) signIn(t *testing.T) (NewSession, error) {
	t.Helper()
	redirect, err := world.svc.BeginSSOLogin(t.Context(), world.c, "dev@corp.example")
	require.NoError(t, err)
	return world.svc.CompleteSSOLogin(t.Context(), world.c, redirect.State, redirect.State, "code")
}

func TestSSOConfigurationNeedsAnOwnerAndAVerifiedDomain(t *testing.T) {
	t.Parallel()
	world := newSSOWorld(t)
	ctx := t.Context()

	empty, err := world.svc.SSOConfig(ctx, world.owner, world.org)
	require.NoError(t, err)
	assert.Empty(t, empty.OrgID)

	other := ssoInput
	other.EmailDomain = "not-ours.example"
	_, err = world.svc.PutSSOConfig(ctx, world.c, world.owner, world.org, other)
	requireReason(t, err, reason.DomainNotVerified)

	for name, change := range map[string]func(*SSOInput){
		"owner role": func(in *SSOInput) { in.DefaultRole = model.RoleOwner },
		"bad issuer": func(in *SSOInput) { in.Issuer = "ftp://idp" },
		"no secret":  func(in *SSOInput) { in.ClientSecret = "" },
		"no client":  func(in *SSOInput) { in.ClientID = "" },
	} {
		bad := ssoInput
		change(&bad)
		_, err = world.svc.PutSSOConfig(ctx, world.c, world.owner, world.org, bad)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}

	world.configure(t, ssoInput)
	stored, err := world.svc.SSOConfig(ctx, world.owner, world.org)
	require.NoError(t, err)
	assert.Empty(t, stored.ClientSecretSealed, "the secret is never read back")

	// The secret is kept only for the same issuer and client.
	keep := ssoInput
	keep.ClientSecret = ""
	world.configure(t, keep)
	keep.Issuer = "https://other.example"
	_, err = world.svc.PutSSOConfig(ctx, world.c, world.owner, world.org, keep)
	require.ErrorIs(t, err, model.ErrInvalid)

	admin, user := world.signup(t, "admin@example.com")
	require.NoError(t, world.store.AddMembership(ctx, model.Membership{OrgID: world.org, UserID: user.ID, Role: model.RoleAdmin, CreatedAt: epoch}))
	_, err = world.svc.SSOConfig(ctx, admin, world.org)
	requireReason(t, err, reason.UnauthorizedScope)
}

func TestSSOSignInJoinsWithTheDefaultRoleAndStaysInItsOrganization(t *testing.T) {
	t.Parallel()
	world := newSSOWorld(t)
	ctx := t.Context()
	world.configure(t, ssoInput)

	session, err := world.signIn(t)
	require.NoError(t, err)
	assert.Equal(t, world.org, session.Session.SSOOrgID)
	assert.Equal(t, ssoInput.ClientSecret, world.idp.client.ClientSecret)
	assert.Equal(t, pkceChallenge(world.idp.verifier), world.idp.request.CodeChallenge)
	assert.True(t, session.Session.MFAAt.IsZero(), "the provider asserted one factor")

	principal, err := world.svc.SessionPrincipal(ctx, session.Token, "")
	require.NoError(t, err)
	assert.Equal(t, world.org, principal.OrgID)
	assert.Equal(t, model.RoleDeveloper.Scopes(), principal.Scopes)

	// It manages neither the account nor another organization.
	_, _, err = world.svc.CreateOrganization(ctx, world.c, session.Token, "mine", "Mine")
	requireReason(t, err, reason.UnauthorizedScope)
	_, err = world.svc.EnrollTOTP(ctx, world.c, session.Token, testPassword)
	requireReason(t, err, reason.UnauthorizedScope)

	// The provider must have said so for it to count as multi-factor.
	world.require(model.AccessRules{RequireMFA: true})
	_, err = world.svc.SessionPrincipal(ctx, session.Token, world.org)
	requireReason(t, err, reason.MFARequired)
	world.idp.claims.MultiFactor = true
	strong, err := world.signIn(t)
	require.NoError(t, err)
	_, err = world.svc.SessionPrincipal(ctx, strong.Token, world.org)
	require.NoError(t, err)

	// Turning the provider off ends its sessions.
	off := ssoInput
	world.rules.byOrg = map[model.OrgID]model.AccessRules{}
	_, err = world.svc.Authenticate(ctx, session.Token)
	require.NoError(t, err)
	require.NoError(t, world.store.PutSSOConfig(ctx, model.SSOConfig{
		OrgID: world.org, Issuer: off.Issuer, ClientID: off.ClientID, ClientSecretSealed: []byte{1}, EmailDomain: off.EmailDomain,
		DefaultRole: off.DefaultRole, UpdatedAt: epoch,
	}))
	_, err = world.svc.Authenticate(ctx, session.Token)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestSSOSignInRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		claim func(*ports.OIDCClaims)
	}{
		{name: "another domain", claim: func(c *ports.OIDCClaims) { c.Email = "dev@example.com" }},
		{name: "unverified address", claim: func(c *ports.OIDCClaims) { c.EmailUnverified = true }},
		{name: "wrong nonce", claim: func(c *ports.OIDCClaims) { c.Nonce = "replayed" }},
		{name: "no address", claim: func(c *ports.OIDCClaims) { c.Email = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			world := newSSOWorld(t)
			world.configure(t, ssoInput)
			tt.claim(&world.idp.claims)
			_, err := world.signIn(t)
			require.ErrorIs(t, err, model.ErrUnauthenticated)
		})
	}
}

func TestSSOStateBelongsToOneBrowserAndOneAnswer(t *testing.T) {
	t.Parallel()
	world := newSSOWorld(t)
	ctx := t.Context()
	world.configure(t, ssoInput)

	_, err := world.svc.BeginSSOLogin(ctx, world.c, "a@nowhere.example")
	requireReason(t, err, reason.NotFound)
	redirect, err := world.svc.BeginSSOLogin(ctx, world.c, "dev@corp.example")
	require.NoError(t, err)
	_, err = world.svc.CompleteSSOLogin(ctx, world.c, redirect.State, "csso_another_browser", "code")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = world.svc.CompleteSSOLogin(ctx, world.c, redirect.State, redirect.State, "code")
	require.NoError(t, err)
	_, err = world.svc.CompleteSSOLogin(ctx, world.c, redirect.State, redirect.State, "code")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "single use")
}

func TestSSOTakesOverAnAccountNobodyConfirmed(t *testing.T) {
	t.Parallel()
	world := newSSOWorld(t)
	ctx := t.Context()
	world.configure(t, ssoInput)
	require.NoError(t, world.svc.SignUp(ctx, world.c, "dev@corp.example", testPassword))
	_, err := world.signIn(t)
	require.NoError(t, err)
	_, err = world.svc.Login(ctx, world.c, "dev@corp.example", testPassword)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the registrant's password is gone")
}
