package oauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func TestCache(t *testing.T) {
	t.Parallel()
	tokenCache := newCache(time.Minute, 4)
	principal := model.Principal{OrgID: "org_a", GrantID: "ogr_a"}
	hashOf := func(i int) []byte { return []byte(fmt.Sprintf("hash-%d", i)) }

	tokenCache.put(hashOf(0), principal, resource, epoch, epoch.Add(time.Minute), tokenCache.generation())
	got, res, ok := tokenCache.get(hashOf(0), epoch)
	require.True(t, ok)
	assert.Equal(t, principal, got)
	assert.Equal(t, resource, res)
	_, _, ok = tokenCache.get(hashOf(0), epoch.Add(time.Minute))
	assert.False(t, ok, "expired")
	_, _, ok = tokenCache.get(hashOf(0), epoch)
	assert.False(t, ok, "expired entries are dropped")

	// A lookup that raced an invalidation does not repopulate the cache.
	gen := tokenCache.generation()
	tokenCache.invalidateGrant("ogr_other")
	tokenCache.put(hashOf(1), principal, resource, epoch, epoch.Add(time.Minute), gen)
	_, _, ok = tokenCache.get(hashOf(1), epoch)
	assert.False(t, ok)

	// Full: expired entries go first, then half of the rest.
	gen = tokenCache.generation()
	for i := range 4 {
		tokenCache.put(hashOf(i), principal, resource, epoch, epoch.Add(time.Duration(i+1)*time.Second), gen)
	}
	tokenCache.put(hashOf(9), principal, resource, epoch.Add(2*time.Second), epoch.Add(time.Minute), gen)
	assert.Len(t, tokenCache.entries, 3, "two expired entries evicted, one added")
	for i := 10; i < 12; i++ {
		tokenCache.put(hashOf(i), principal, resource, epoch, epoch.Add(time.Minute), gen)
	}
	assert.LessOrEqual(t, len(tokenCache.entries), 4)

	tokenCache.invalidateHash(hashOf(9))
	_, _, ok = tokenCache.get(hashOf(9), epoch)
	assert.False(t, ok)
	tokenCache.invalidateGrant("ogr_a")
	assert.Empty(t, tokenCache.entries)
	tokenCache.invalidateGrant("")

	off := newCache(-1, 10)
	off.put(hashOf(0), principal, resource, epoch, epoch.Add(time.Minute), off.generation())
	_, _, ok = off.get(hashOf(0), epoch)
	assert.False(t, ok, "a negative TTL disables the cache")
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
