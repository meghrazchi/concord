package oauth

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func keyOf(i int) cacheKey { return cacheKey{byte(i)} }

func entryOf(grant model.OAuthGrantID, client model.OAuthClientID, org model.OrgID, expires time.Time) cacheEntry {
	return cacheEntry{
		principal: model.Principal{OrgID: org, GrantID: grant}, clientID: client, resource: resource,
		cachedAt: epoch, expires: expires,
	}
}

func TestCache(t *testing.T) {
	t.Parallel()
	tokenCache := newCache(time.Minute, 5*time.Second, 4)
	entry := entryOf("ogr_a", "ocl_a", "org_a", epoch.Add(time.Minute))

	tokenCache.put(keyOf(0), entry, epoch, tokenCache.generation())
	got, ok := tokenCache.get(keyOf(0), epoch)
	require.True(t, ok)
	assert.Equal(t, entry, got)
	_, ok = tokenCache.get(keyOf(0), epoch.Add(time.Minute))
	assert.False(t, ok, "expired")
	_, ok = tokenCache.get(keyOf(0), epoch)
	assert.False(t, ok, "expired entries are dropped")

	// A lookup that raced an invalidation does not repopulate the cache.
	gen := tokenCache.generation()
	tokenCache.invalidateGrant("ogr_other")
	tokenCache.put(keyOf(1), entry, epoch, gen)
	_, ok = tokenCache.get(keyOf(1), epoch)
	assert.False(t, ok)

	// Full: expired entries go first, then half of the rest.
	gen = tokenCache.generation()
	for i := range 4 {
		short := entry
		short.expires = epoch.Add(time.Duration(i+1) * time.Second)
		tokenCache.put(keyOf(i), short, epoch, gen)
	}
	tokenCache.put(keyOf(9), entry, epoch.Add(2*time.Second), gen)
	assert.Len(t, tokenCache.entries, 3, "two expired entries evicted, one added")
	for i := 10; i < 12; i++ {
		tokenCache.put(keyOf(i), entry, epoch, gen)
	}
	assert.LessOrEqual(t, len(tokenCache.entries), 4)

	tokenCache.invalidateKey(keyOf(9))
	_, ok = tokenCache.get(keyOf(9), epoch)
	assert.False(t, ok)
	assert.Positive(t, tokenCache.invalidateGrant("ogr_a"))
	assert.Empty(t, tokenCache.entries)
	assert.Zero(t, tokenCache.invalidateGrant(""))

	off := newCache(-1, 0, 10)
	off.put(keyOf(0), entry, epoch, off.generation())
	_, ok = off.get(keyOf(0), epoch)
	assert.False(t, ok, "a negative TTL disables the cache")
}

// TestCacheEvictsPerScope: each scope drops exactly what it names.
func TestCacheEvictsPerScope(t *testing.T) {
	t.Parallel()
	expires := epoch.Add(time.Minute)
	tests := map[string]struct {
		evict   func(*cache) int
		dropped []int // keyOf indexes that must be gone
	}{
		"grant":        {func(c *cache) int { return c.invalidateGrant("ogr_1") }, []int{1}},
		"client":       {func(c *cache) int { return c.invalidateClient("ocl_1") }, []int{1, 2}},
		"organization": {func(c *cache) int { return c.invalidateOrg("org_1") }, []int{1, 2, 3}},
		"unknown":      {func(c *cache) int { return c.invalidateOrg("org_none") }, nil},
		"no client ID": {func(c *cache) int { return c.invalidateClient("") }, nil},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCache(time.Minute, time.Second, 10)
			c.put(keyOf(1), entryOf("ogr_1", "ocl_1", "org_1", expires), epoch, c.generation())
			c.put(keyOf(2), entryOf("ogr_2", "ocl_1", "org_1", expires), epoch, c.generation())
			c.put(keyOf(3), entryOf("ogr_3", "ocl_3", "org_1", expires), epoch, c.generation())
			c.put(keyOf(4), entryOf("ogr_4", "ocl_4", "org_4", expires), epoch, c.generation())
			assert.Equal(t, len(tc.dropped), tc.evict(c))
			for i := 1; i <= 4; i++ {
				_, ok := c.get(keyOf(i), epoch)
				assert.Equal(t, !slices.Contains(tc.dropped, i), ok, "entry %d", i)
			}
		})
	}
}

// TestCacheDegradedServesOnlyRecentEntries: while invalidations cannot be
// received an entry is served for DegradedCacheTTL after it was cached, not
// for CacheTTL; a non-positive DegradedCacheTTL serves nothing.
func TestCacheDegradedServesOnlyRecentEntries(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		degradedTTL time.Duration
		age         time.Duration
		served      bool
	}{
		"younger than the degraded TTL": {5 * time.Second, 4 * time.Second, true},
		"as old as the degraded TTL":    {5 * time.Second, 5 * time.Second, false},
		"older":                         {5 * time.Second, 20 * time.Second, false},
		"negative degraded TTL":         {-1, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCache(time.Minute, tc.degradedTTL, 10)
			c.put(keyOf(1), entryOf("ogr_1", "ocl_1", "org_1", epoch.Add(time.Minute)), epoch, c.generation())
			c.setDegraded(true)
			_, ok := c.get(keyOf(1), epoch.Add(tc.age))
			assert.Equal(t, tc.served, ok)
		})
	}
}

func TestCacheClearCountsAsAnInvalidation(t *testing.T) {
	t.Parallel()
	c := newCache(time.Minute, time.Second, 10)
	gen := c.generation()
	c.put(keyOf(1), entryOf("ogr_1", "ocl_1", "org_1", epoch.Add(time.Minute)), epoch, gen)
	c.clear()
	assert.Empty(t, c.entries)
	c.put(keyOf(2), entryOf("ogr_1", "ocl_1", "org_1", epoch.Add(time.Minute)), epoch, gen)
	assert.Empty(t, c.entries, "a lookup that started before the clear is not cached")
}

// TestCacheDisabledReadsThrough: with the cache off every call sees the
// store at once, here a revocation made by another replica.
func TestCacheDisabledReadsThrough(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	svc := f.with(t, func(_ *Deps, c *Config) { c.CacheTTL = -1 })
	client := f.register(t)
	tok := f.tokens(t, client, f.ann, f.orgA, model.ScopeSendTx)
	_, err := svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err)
	// Another replica (f.svc) revokes; svc has no cache to clear.
	require.NoError(t, f.svc.Revoke(ctx, f.c, string(client.ID), tok.AccessToken))
	_, err = svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

type failIDs struct{}

func (failIDs) NewUUID() (model.UUID, error) { return model.NilUUID, errors.New("no ids") }

type failTx struct{ ports.Transactor }

func (failTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return errors.New("tx down")
}

type failLimiter struct{}

func (failLimiter) Allow(context.Context, string, ports.RateLimit, int) (ports.RateDecision, error) {
	return ports.RateDecision{}, errors.New("limiter down")
}

type failMembers struct {
	ports.IdentityStore
}

func (failMembers) GetMembership(context.Context, model.OrgID, model.UserID) (model.Membership, error) {
	return model.Membership{}, errors.New("members down")
}

func (failMembers) ListUserMemberships(context.Context, model.UserID) ([]model.Membership, error) {
	return nil, errors.New("members down")
}

func (failMembers) AppendIdentityEvent(context.Context, model.IdentityEvent) error {
	return errors.New("members down")
}

func TestDependencyFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	ann := "sess-ann@example.test"
	decision := Decision{Request: authReq(client, "send:tx"), OrgID: string(fixture.orgA), Scopes: []string{"send:tx"}}

	noRand := fixture.with(t, func(d *Deps, _ *Config) { d.Rand = errReader{} })
	_, err := noRand.Authorize(ctx, fixture.c, ann, decision)
	require.Error(t, err)
	_, err = noRand.exchange(ctx, fixture.c, client, TokenRequest{Code: fixture.code(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx), RedirectURI: redirect, CodeVerifier: verifier})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	tok := fixture.tokens(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	_, err = noRand.refresh(ctx, fixture.c, client, TokenRequest{RefreshToken: tok.RefreshToken})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, err = fixture.refresh(client, tok.RefreshToken)
	require.NoError(t, err, "a failed rotation rolls back")

	noIDs := fixture.with(t, func(d *Deps, _ *Config) { d.IDs = failIDs{} })
	_, err = noIDs.RegisterClient(ctx, fixture.c, Registration{RedirectURIs: []string{redirect}})
	require.Error(t, err)
	_, err = noIDs.Authorize(ctx, fixture.c, ann, decision)
	require.Error(t, err)

	noTx := fixture.with(t, func(d *Deps, _ *Config) { d.Tx = failTx{} })
	_, err = noTx.Authorize(ctx, fixture.c, ann, decision)
	require.ErrorContains(t, err, "tx down", "consent is strictly audited")
	consent, err := noTx.StartAuthorization(ctx, fixture.c, ann, authReq(client, ""))
	require.NoError(t, err)
	assert.Empty(t, consent.Orgs[0].Name, "a missing organization name does not block consent")
	_, err = noTx.Token(ctx, fixture.c, TokenRequest{
		GrantType: GrantAuthorizationCode, ClientID: string(client.ID),
		Code: fixture.code(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx), RedirectURI: redirect, CodeVerifier: verifier,
	})
	require.NoError(t, err, "token audit is best effort")
	assert.Contains(t, fixture.logs.String(), "oauth audit failed")
	grants, err := fixture.svc.ListGrants(ctx, ann)
	require.NoError(t, err)
	require.ErrorContains(t, noTx.RevokeGrant(ctx, fixture.c, ann, string(grants[0].ID)), "tx down")

	noLimiter := fixture.with(t, func(d *Deps, _ *Config) { d.Limiter = failLimiter{} })
	_, err = noLimiter.RegisterClient(ctx, fixture.c, Registration{RedirectURIs: []string{redirect}})
	require.ErrorIs(t, err, model.ErrUnavailable)

	noMembers := fixture.with(t, func(d *Deps, _ *Config) { d.Members = failMembers{fixture.ident} })
	_, err = noMembers.StartAuthorization(ctx, fixture.c, ann, authReq(client, ""))
	require.ErrorContains(t, err, "members down")
	_, err = noMembers.Authorize(ctx, fixture.c, ann, decision)
	require.ErrorContains(t, err, "members down")
	_, err = noMembers.exchange(ctx, fixture.c, client, TokenRequest{Code: fixture.code(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx), RedirectURI: redirect, CodeVerifier: verifier})
	require.ErrorContains(t, err, "members down")
	_, err = noMembers.AuthenticateAccessToken(ctx, tok.AccessToken+"", resource)
	require.Error(t, err)
	_, err = noMembers.RegisterClient(ctx, identity.Client{}, Registration{RedirectURIs: []string{redirect}})
	require.NoError(t, err, "the identity trail is best effort")
	assert.Contains(t, fixture.logs.String(), "oauth identity trail failed")
}

func TestAccessTokenOfMemberFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	client := f.register(t)
	tok := f.tokens(t, client, f.ann, f.orgA, model.ScopeSendTx)
	noMembers := f.with(t, func(d *Deps, _ *Config) { d.Members = failMembers{f.ident} })
	_, err := noMembers.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.NotErrorIs(t, err, model.ErrUnauthenticated, "an outage is not a bad token")
	_, err = f.svc.AuthenticateAccessToken(ctx, "concord_oat_short", resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.AuthenticateAccessToken(ctx, "concord_live_x", resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	assert.Equal(t, "unknown", ipKey(identity.Client{}))
}
