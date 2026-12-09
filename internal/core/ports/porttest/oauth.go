package porttest

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// OAuthFactory returns a fresh OAuth store and the identity store whose
// users and organizations its grants reference.
type OAuthFactory func(t *testing.T) (ports.OAuthStore, ports.IdentityStore)

// RunOAuthStoreSuite checks ports.OAuthStore.
func RunOAuthStoreSuite(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	t.Run("clients", func(t *testing.T) { runOAuthClients(t, newStore) })
	t.Run("authorization codes", func(t *testing.T) { runOAuthCodes(t, newStore) })
	t.Run("code race", func(t *testing.T) { runOAuthCodeRace(t, newStore) })
	t.Run("access tokens", func(t *testing.T) { runOAuthAccess(t, newStore) })
	t.Run("refresh rotation", func(t *testing.T) { runOAuthRotation(t, newStore) })
	t.Run("rotation race", func(t *testing.T) { runOAuthRotationRace(t, newStore) })
	t.Run("token revocation", func(t *testing.T) { runOAuthRevokeToken(t, newStore) })
	t.Run("grants", func(t *testing.T) { runOAuthGrants(t, newStore) })
	t.Run("purge", func(t *testing.T) { runOAuthPurge(t, newStore) })
}

// oauthFixture is a client, a user who is a member of an organization, and
// helpers to issue grants for them.
type oauthFixture struct {
	s      ports.OAuthStore
	id     ports.IdentityStore
	client model.OAuthClient
	user   model.User
	org    model.OrgID
}

func newOAuthFixture(t *testing.T, newStore OAuthFactory) *oauthFixture {
	t.Helper()
	s, id := newStore(t)
	f := &oauthFixture{s: s, id: id}
	f.user = newUser(t, id)
	f.org = f.newOrg(t, f.user)
	f.client = f.newClient(t, 0)
	return f
}

func (f *oauthFixture) newOrg(t *testing.T, owner model.User) model.OrgID {
	t.Helper()
	org := model.Organization{
		ID: model.NewOrgID(newUUID(t)), Slug: unique("org-"), Name: "OAuth Org",
		TrustTier: model.TrustProbation, CreatedAt: base,
	}
	require.NoError(t, f.id.CreateOrganization(t.Context(), org,
		model.Membership{OrgID: org.ID, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: base}))
	return org.ID
}

func (f *oauthFixture) newClient(t *testing.T, n int) model.OAuthClient {
	t.Helper()
	c := model.OAuthClient{
		ID: model.NewOAuthClientID(newUUID(t)), Name: unique("Client "),
		RedirectURIs: []string{"https://app.example.org/cb", "http://127.0.0.1/callback"},
		CreatedAt:    at(n),
	}
	require.NoError(t, f.s.CreateOAuthClient(t.Context(), c))
	return c
}

// authorize stores a grant (expiring at n+86400) and its code (n+60).
func (f *oauthFixture) authorize(t *testing.T, client model.OAuthClient, n int) (model.OAuthGrant, model.OAuthCode) {
	t.Helper()
	grant := model.OAuthGrant{
		ID: model.NewOAuthGrantID(newUUID(t)), OrgID: f.org, UserID: f.user.ID, ClientID: client.ID,
		Scopes:   []model.Scope{model.ScopeSendTx, model.ScopeDNSRead},
		Resource: "https://mcp.example.org/mcp", CreatedAt: at(n), ExpiresAt: at(n + 86400),
	}
	c := model.OAuthCode{
		Hash: hashOf(unique("code")), GrantID: grant.ID, OrgID: f.org, ClientID: client.ID,
		RedirectURI: client.RedirectURIs[0], CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		CreatedAt: at(n), ExpiresAt: at(n + 60),
	}
	require.NoError(t, f.s.CreateOAuthAuthorization(t.Context(), grant, c))
	return grant, c
}

func (f *oauthFixture) token(kind model.OAuthTokenKind, g model.OAuthGrant, n, ttl int) model.OAuthToken {
	return model.OAuthToken{
		Hash: hashOf(unique(string(kind))), Kind: kind, GrantID: g.ID, OrgID: g.OrgID,
		Scopes: g.Scopes, CreatedAt: at(n), ExpiresAt: at(n + ttl),
	}
}

// issue stores an access and a refresh token for g at n.
func (f *oauthFixture) issue(t *testing.T, g model.OAuthGrant, n int) (access, refresh model.OAuthToken) {
	t.Helper()
	access = f.token(model.OAuthAccessToken, g, n, 3600)
	refresh = f.token(model.OAuthRefreshToken, g, n, 30*86400)
	require.NoError(t, f.s.IssueOAuthTokens(t.Context(), g.ID, []model.OAuthToken{access, refresh}, at(n)))
	return access, refresh
}

func runOAuthClients(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	fixture := newOAuthFixture(t, newStore)

	got, err := fixture.s.GetOAuthClient(ctx, fixture.client.ID)
	require.NoError(t, err)
	assert.Equal(t, fixture.client.Name, got.Name)
	assert.Equal(t, fixture.client.RedirectURIs, got.RedirectURIs)
	sameTime(t, fixture.client.CreatedAt, got.CreatedAt)
	assert.True(t, got.LastUsedAt.IsZero())

	require.ErrorIs(t, fixture.s.CreateOAuthClient(ctx, fixture.client), model.ErrConflict)
	_, err = fixture.s.GetOAuthClient(ctx, model.NewOAuthClientID(newUUID(t)))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fixture.s.GetOAuthClient(ctx, "ocl_garbage")
	require.ErrorIs(t, err, model.ErrNotFound)

	for name, mutate := range map[string]func(*model.OAuthClient){
		"no id":       func(c *model.OAuthClient) { c.ID = "" },
		"no name":     func(c *model.OAuthClient) { c.Name = "" },
		"no redirect": func(c *model.OAuthClient) { c.RedirectURIs = nil },
		"no time":     func(c *model.OAuthClient) { c.CreatedAt = time.Time{} },
	} {
		c := model.OAuthClient{ID: model.NewOAuthClientID(newUUID(t)), Name: "x", RedirectURIs: []string{"https://x.example/cb"}, CreatedAt: base}
		mutate(&c)
		require.ErrorIs(t, fixture.s.CreateOAuthClient(ctx, c), model.ErrInvalid, name)
	}
}

func runOAuthCodes(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	fixture := newOAuthFixture(t, newStore)
	authorizedGrant, issuedCode := fixture.authorize(t, fixture.client, 0)

	// Invalid and dangling authorizations store nothing.
	bad := authorizedGrant
	bad.ID = model.NewOAuthGrantID(newUUID(t))
	badCode := issuedCode
	badCode.Hash = hashOf(unique("code"))
	require.ErrorIs(t, fixture.s.CreateOAuthAuthorization(ctx, bad, badCode), model.ErrInvalid, "code of another grant")
	badCode.GrantID = bad.ID
	short := badCode
	short.Hash = []byte{1, 2}
	require.ErrorIs(t, fixture.s.CreateOAuthAuthorization(ctx, bad, short), model.ErrInvalid, "short hash")
	ghostClient := bad
	ghostClient.ClientID = model.NewOAuthClientID(newUUID(t))
	ghostCode := badCode
	ghostCode.ClientID = ghostClient.ClientID
	require.ErrorIs(t, fixture.s.CreateOAuthAuthorization(ctx, ghostClient, ghostCode), model.ErrNotFound, "unknown client")
	ghostUser := bad
	ghostUser.UserID = model.NewUserID(newUUID(t))
	require.ErrorIs(t, fixture.s.CreateOAuthAuthorization(ctx, ghostUser, badCode), model.ErrNotFound, "unknown user")
	dup := issuedCode
	dup.Hash = hashOf(unique("code"))
	require.ErrorIs(t, fixture.s.CreateOAuthAuthorization(ctx, authorizedGrant, dup), model.ErrConflict, "grant id exists")
	_, _, err := fixture.s.ConsumeOAuthCode(ctx, badCode.Hash, at(1))
	require.ErrorIs(t, err, model.ErrNotFound, "a refused authorization left a code behind")

	// Expired and unknown codes are not found and change nothing.
	_, _, err = fixture.s.ConsumeOAuthCode(ctx, issuedCode.Hash, at(60))
	require.ErrorIs(t, err, model.ErrNotFound, "expired")
	_, _, err = fixture.s.ConsumeOAuthCode(ctx, hashOf("nope"), at(1))
	require.ErrorIs(t, err, model.ErrNotFound, "unknown")

	code, grant, err := fixture.s.ConsumeOAuthCode(ctx, issuedCode.Hash, at(5))
	require.NoError(t, err)
	assert.Equal(t, authorizedGrant.ID, code.GrantID)
	assert.Equal(t, issuedCode.RedirectURI, code.RedirectURI)
	assert.Equal(t, issuedCode.CodeChallenge, code.CodeChallenge)
	assert.Equal(t, fixture.client.ID, code.ClientID)
	sameTime(t, at(5), code.UsedAt)
	assert.Equal(t, authorizedGrant.Scopes, grant.Scopes)
	assert.Equal(t, authorizedGrant.Resource, grant.Resource)
	assert.Equal(t, fixture.user.ID, grant.UserID)
	assert.Equal(t, fixture.org, grant.OrgID)
	assert.True(t, grant.Live(at(5)))

	// Tokens issued under the grant die when the code is replayed.
	access, _ := fixture.issue(t, grant, 6)
	_, revoked, err := fixture.s.ConsumeOAuthCode(ctx, issuedCode.Hash, at(7))
	require.ErrorIs(t, err, model.ErrConflict, "replayed code")
	assert.Equal(t, authorizedGrant.ID, revoked.ID)
	_, err = fixture.s.GetOAuthAccessToken(ctx, access.Hash, at(8))
	require.ErrorIs(t, err, model.ErrNotFound, "a replayed code revokes the grant")
	list, err := fixture.s.ListOAuthGrants(ctx, fixture.user.ID, at(8))
	require.NoError(t, err)
	assert.Empty(t, list)
}

func runOAuthCodeRace(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	f := newOAuthFixture(t, newStore)
	_, c := f.authorize(t, f.client, 0)
	errs := race(raceCount, func(int) error {
		_, _, err := f.s.ConsumeOAuthCode(t.Context(), c.Hash, at(1))
		return err //nolint:wrapcheck // compared with errors.Is by exactlyOneWins.
	})
	exactlyOneWins(t, errs, model.ErrConflict)
}

func runOAuthAccess(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	fixture := newOAuthFixture(t, newStore)
	_, c := fixture.authorize(t, fixture.client, 0)
	_, grant, err := fixture.s.ConsumeOAuthCode(ctx, c.Hash, at(1))
	require.NoError(t, err)

	access, refresh := fixture.issue(t, grant, 2)
	got, err := fixture.s.GetOAuthAccessToken(ctx, access.Hash, at(3))
	require.NoError(t, err)
	assert.Equal(t, grant.ID, got.Grant.ID)
	assert.Equal(t, fixture.org, got.Grant.OrgID)
	assert.Equal(t, access.Scopes, got.Token.Scopes)
	assert.Equal(t, model.OAuthAccessToken, got.Token.Kind)
	sameTime(t, access.ExpiresAt, got.Token.ExpiresAt)
	p := got.Principal()
	assert.Equal(t, grant.ID, p.GrantID)
	assert.Equal(t, model.CredentialMCP, p.Kind)

	_, err = fixture.s.GetOAuthAccessToken(ctx, refresh.Hash, at(3))
	require.ErrorIs(t, err, model.ErrNotFound, "a refresh token is not an access token")
	_, err = fixture.s.GetOAuthAccessToken(ctx, access.Hash, access.ExpiresAt)
	require.ErrorIs(t, err, model.ErrNotFound, "expired")

	// The client records its last use.
	cl, err := fixture.s.GetOAuthClient(ctx, fixture.client.ID)
	require.NoError(t, err)
	sameTime(t, at(2), cl.LastUsedAt)

	// Conflicting hashes, malformed tokens and dead grants are refused.
	require.ErrorIs(t, fixture.s.IssueOAuthTokens(ctx, grant.ID, []model.OAuthToken{access}, at(4)), model.ErrConflict)
	bad := fixture.token(model.OAuthAccessToken, grant, 4, 60)
	bad.Kind = "bearer"
	require.ErrorIs(t, fixture.s.IssueOAuthTokens(ctx, grant.ID, []model.OAuthToken{bad}, at(4)), model.ErrInvalid)
	other := fixture.token(model.OAuthAccessToken, grant, 4, 60)
	other.GrantID = model.NewOAuthGrantID(newUUID(t))
	require.ErrorIs(t, fixture.s.IssueOAuthTokens(ctx, grant.ID, []model.OAuthToken{other}, at(4)), model.ErrInvalid, "token of another grant")
	ghost := fixture.token(model.OAuthAccessToken, grant, 4, 60)
	require.ErrorIs(t, fixture.s.IssueOAuthTokens(ctx, model.NewOAuthGrantID(newUUID(t)), []model.OAuthToken{ghost}, at(4)), model.ErrInvalid)
	_, err = fixture.s.RevokeOAuthGrant(ctx, fixture.user.ID, grant.ID, at(5), model.OAuthRevokedByUser)
	require.NoError(t, err)
	require.ErrorIs(t, fixture.s.IssueOAuthTokens(ctx, grant.ID, []model.OAuthToken{ghost}, at(6)), model.ErrNotFound, "revoked grant")
	_, err = fixture.s.GetOAuthAccessToken(ctx, access.Hash, at(6))
	require.ErrorIs(t, err, model.ErrNotFound, "revoked grant")
}

func runOAuthRotation(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	fixture := newOAuthFixture(t, newStore)
	_, c := fixture.authorize(t, fixture.client, 0)
	_, grant, err := fixture.s.ConsumeOAuthCode(ctx, c.Hash, at(1))
	require.NoError(t, err)
	access1, refresh1 := fixture.issue(t, grant, 2)

	called := 0
	tokensOf := func(n int) []model.OAuthToken {
		a := fixture.token(model.OAuthAccessToken, grant, n, 3600)
		r := fixture.token(model.OAuthRefreshToken, grant, n, 30*86400)
		a.GrantID, a.OrgID, r.GrantID, r.OrgID = "", "", "", ""
		return []model.OAuthToken{a, r}
	}
	next := func(tokens []model.OAuthToken) func(model.OAuthGrant) ([]model.OAuthToken, error) {
		return func(got model.OAuthGrant) ([]model.OAuthToken, error) {
			called++
			assert.Equal(t, grant.ID, got.ID, "next sees the token's grant")
			assert.Equal(t, grant.Scopes, got.Scopes)
			assert.Equal(t, grant.Resource, got.Resource)
			return tokens, nil
		}
	}

	// Another client, an unknown or an access token rotate nothing.
	other := fixture.newClient(t, 0)
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, refresh1.Hash, other.ID, at(3), next(tokensOf(3)))
	require.ErrorIs(t, err, model.ErrNotFound, "other client")
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, hashOf("nope"), fixture.client.ID, at(3), next(tokensOf(3)))
	require.ErrorIs(t, err, model.ErrNotFound, "unknown")
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, access1.Hash, fixture.client.ID, at(3), next(tokensOf(3)))
	require.ErrorIs(t, err, model.ErrNotFound, "access token")
	assert.Zero(t, called, "next runs only for a rotation that can happen")

	// An error from next rolls the rotation back.
	refused := errors.New("refused")
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, refresh1.Hash, fixture.client.ID, at(3),
		func(model.OAuthGrant) ([]model.OAuthToken, error) { return nil, refused })
	require.ErrorIs(t, err, refused)
	bad := tokensOf(3)
	bad[0].Kind = "bearer"
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, refresh1.Hash, fixture.client.ID, at(3), next(bad))
	require.ErrorIs(t, err, model.ErrInvalid, "a malformed new token")
	_, err = fixture.s.GetOAuthAccessToken(ctx, bad[1].Hash, at(3))
	require.ErrorIs(t, err, model.ErrNotFound, "nothing of a refused rotation was stored")

	gen2 := tokensOf(4)
	got, err := fixture.s.RotateOAuthRefreshToken(ctx, refresh1.Hash, fixture.client.ID, at(4), next(gen2))
	require.NoError(t, err)
	assert.Equal(t, grant.ID, got.ID)
	a2, err := fixture.s.GetOAuthAccessToken(ctx, gen2[0].Hash, at(5))
	require.NoError(t, err, "the new access token works")
	assert.Equal(t, grant.ID, a2.Grant.ID)
	assert.Equal(t, fixture.org, a2.Token.OrgID)
	_, err = fixture.s.GetOAuthAccessToken(ctx, access1.Hash, at(5))
	require.NoError(t, err, "rotation leaves the previous access token alone until it expires")

	gen3 := tokensOf(6)
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, gen2[1].Hash, fixture.client.ID, at(6), next(gen3))
	require.NoError(t, err)

	// Reusing the first refresh token revokes the whole family.
	before := called
	revoked, err := fixture.s.RotateOAuthRefreshToken(ctx, refresh1.Hash, fixture.client.ID, at(7), next(tokensOf(7)))
	assert.Equal(t, before, called, "next is not called on reuse")
	require.ErrorIs(t, err, model.ErrConflict)
	assert.Equal(t, grant.ID, revoked.ID)
	for _, h := range [][]byte{access1.Hash, gen2[0].Hash, gen3[0].Hash} {
		_, err = fixture.s.GetOAuthAccessToken(ctx, h, at(8))
		require.ErrorIs(t, err, model.ErrNotFound, "reuse revokes every token of the family")
	}
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, gen3[1].Hash, fixture.client.ID, at(9), next(tokensOf(9)))
	require.ErrorIs(t, err, model.ErrNotFound, "the newest refresh token is dead too")

	// An expired refresh token rotates nothing.
	_, c2 := fixture.authorize(t, fixture.client, 100)
	_, g2, err := fixture.s.ConsumeOAuthCode(ctx, c2.Hash, at(101))
	require.NoError(t, err)
	_, r := fixture.issue(t, g2, 102)
	grant = g2
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, r.Hash, fixture.client.ID, r.ExpiresAt, next(tokensOf(103)))
	require.ErrorIs(t, err, model.ErrNotFound, "expired")
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, r.Hash, fixture.client.ID, at(104), next(tokensOf(104)))
	require.NoError(t, err, "a refused rotation left the token usable")
}

func runOAuthRotationRace(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	f := newOAuthFixture(t, newStore)
	_, c := f.authorize(t, f.client, 0)
	_, g, err := f.s.ConsumeOAuthCode(ctx, c.Hash, at(1))
	require.NoError(t, err)
	_, refresh := f.issue(t, g, 2)
	errs := race(raceCount, func(int) error {
		a := f.token(model.OAuthAccessToken, g, 3, 3600)
		r := f.token(model.OAuthRefreshToken, g, 3, 86400)
		_, err := f.s.RotateOAuthRefreshToken(t.Context(), refresh.Hash, f.client.ID, at(3),
			func(model.OAuthGrant) ([]model.OAuthToken, error) { return []model.OAuthToken{a, r}, nil })
		return err //nolint:wrapcheck // compared with errors.Is by exactlyOneWins.
	})
	exactlyOneWins(t, errs, model.ErrConflict)
}

func runOAuthRevokeToken(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	fixture := newOAuthFixture(t, newStore)
	_, c := fixture.authorize(t, fixture.client, 0)
	_, grant, err := fixture.s.ConsumeOAuthCode(ctx, c.Hash, at(1))
	require.NoError(t, err)
	firstAccess, firstRefresh := fixture.issue(t, grant, 2)
	secondAccess, _ := fixture.issue(t, grant, 3)

	other := fixture.newClient(t, 0)
	_, err = fixture.s.RevokeOAuthToken(ctx, firstAccess.Hash, other.ID, at(4))
	require.ErrorIs(t, err, model.ErrNotFound, "other client")
	_, err = fixture.s.RevokeOAuthToken(ctx, hashOf("nope"), fixture.client.ID, at(4))
	require.ErrorIs(t, err, model.ErrNotFound)

	got, err := fixture.s.RevokeOAuthToken(ctx, firstAccess.Hash, fixture.client.ID, at(4))
	require.NoError(t, err)
	assert.Equal(t, grant.ID, got.ID)
	_, err = fixture.s.GetOAuthAccessToken(ctx, firstAccess.Hash, at(5))
	require.ErrorIs(t, err, model.ErrNotFound, "revoked access token")
	_, err = fixture.s.GetOAuthAccessToken(ctx, secondAccess.Hash, at(5))
	require.NoError(t, err, "revoking an access token leaves its siblings")

	_, err = fixture.s.RevokeOAuthToken(ctx, firstRefresh.Hash, fixture.client.ID, at(6))
	require.NoError(t, err)
	_, err = fixture.s.GetOAuthAccessToken(ctx, secondAccess.Hash, at(7))
	require.ErrorIs(t, err, model.ErrNotFound, "revoking a refresh token revokes the grant")
}

func runOAuthGrants(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	fixture := newOAuthFixture(t, newStore)
	firstGrant, _ := fixture.authorize(t, fixture.client, 0)
	secondGrant, _ := fixture.authorize(t, fixture.client, 10)
	stranger := newUser(t, fixture.id)

	list, err := fixture.s.ListOAuthGrants(ctx, fixture.user.ID, at(20))
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, secondGrant.ID, list[0].ID, "newest first")
	assert.Equal(t, firstGrant.ID, list[1].ID)
	assert.Equal(t, fixture.client.Name, list[0].ClientName)
	assert.Equal(t, firstGrant.Scopes, list[1].Scopes)
	none, err := fixture.s.ListOAuthGrants(ctx, stranger.ID, at(20))
	require.NoError(t, err)
	assert.Empty(t, none)
	expired, err := fixture.s.ListOAuthGrants(ctx, fixture.user.ID, at(86400+5))
	require.NoError(t, err)
	assert.Len(t, expired, 1, "expired grants are not listed")

	_, err = fixture.s.RevokeOAuthGrant(ctx, stranger.ID, firstGrant.ID, at(21), model.OAuthRevokedByUser)
	require.ErrorIs(t, err, model.ErrNotFound, "another user's grant")
	_, err = fixture.s.RevokeOAuthGrant(ctx, fixture.user.ID, model.NewOAuthGrantID(newUUID(t)), at(21), model.OAuthRevokedByUser)
	require.ErrorIs(t, err, model.ErrNotFound)
	got, err := fixture.s.RevokeOAuthGrant(ctx, fixture.user.ID, firstGrant.ID, at(21), model.OAuthRevokedByUser)
	require.NoError(t, err)
	sameTime(t, at(21), got.RevokedAt)
	assert.Equal(t, model.OAuthRevokedByUser, got.RevokeReason)
	again, err := fixture.s.RevokeOAuthGrant(ctx, fixture.user.ID, firstGrant.ID, at(30), model.OAuthRefreshReuse)
	require.NoError(t, err)
	sameTime(t, at(21), again.RevokedAt, "the first revocation is kept")
	assert.Equal(t, model.OAuthRevokedByUser, again.RevokeReason)

	list, err = fixture.s.ListOAuthGrants(ctx, fixture.user.ID, at(31))
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, secondGrant.ID, list[0].ID)
}

func runOAuthPurge(t *testing.T, newStore OAuthFactory) {
	t.Helper()
	ctx := t.Context()
	fixture := newOAuthFixture(t, newStore)
	unused := fixture.newClient(t, 0)
	fresh := fixture.newClient(t, 5000)

	// The fixture's client gets a used grant at 100; its tokens and code
	// expire long before the cutoff.
	_, c := fixture.authorize(t, fixture.client, 100)
	_, g, err := fixture.s.ConsumeOAuthCode(ctx, c.Hash, at(101))
	require.NoError(t, err)
	access, refresh := fixture.issue(t, g, 102)

	n, err := fixture.s.PurgeOAuth(ctx, ports.OAuthPurge{
		Now: at(100000), UnusedClientsBefore: at(1000), IdleClientsBefore: at(50),
		DeadBefore: at(50000), Limit: 100,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, n.Clients, "only the never-used old client")
	assert.Equal(t, 1, n.Codes)
	assert.Equal(t, 1, n.Tokens, "the expired access token; the refresh token is still live")
	assert.Equal(t, 0, n.Grants)
	_, err = fixture.s.GetOAuthClient(ctx, unused.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fixture.s.GetOAuthClient(ctx, fresh.ID)
	require.NoError(t, err)
	_, err = fixture.s.GetOAuthAccessToken(ctx, access.Hash, at(103))
	require.ErrorIs(t, err, model.ErrNotFound)

	// An idle client goes with its grants and tokens.
	n, err = fixture.s.PurgeOAuth(ctx, ports.OAuthPurge{
		Now: at(200000), UnusedClientsBefore: at(1000), IdleClientsBefore: at(150000),
		DeadBefore: at(1), Limit: 100,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, n.Clients)
	_, err = fixture.s.GetOAuthClient(ctx, fixture.client.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fixture.s.RotateOAuthRefreshToken(ctx, refresh.Hash, fixture.client.ID, at(103),
		func(model.OAuthGrant) ([]model.OAuthToken, error) { return nil, nil })
	require.ErrorIs(t, err, model.ErrNotFound, "the purged client's tokens are gone")
	list, err := fixture.s.ListOAuthGrants(ctx, fixture.user.ID, at(103))
	require.NoError(t, err)
	assert.Empty(t, list)
}
