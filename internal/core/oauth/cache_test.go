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
	c := newCache(time.Minute, 4)
	p := model.Principal{OrgID: "org_a", GrantID: "ogr_a"}
	h := func(i int) []byte { return []byte(fmt.Sprintf("hash-%d", i)) }

	c.put(h(0), p, resource, epoch, epoch.Add(time.Minute), c.generation())
	got, res, ok := c.get(h(0), epoch)
	require.True(t, ok)
	assert.Equal(t, p, got)
	assert.Equal(t, resource, res)
	_, _, ok = c.get(h(0), epoch.Add(time.Minute))
	assert.False(t, ok, "expired")
	_, _, ok = c.get(h(0), epoch)
	assert.False(t, ok, "expired entries are dropped")

	// A lookup that raced an invalidation does not repopulate the cache.
	gen := c.generation()
	c.invalidateGrant("ogr_other")
	c.put(h(1), p, resource, epoch, epoch.Add(time.Minute), gen)
	_, _, ok = c.get(h(1), epoch)
	assert.False(t, ok)

	// Full: expired entries go first, then half of the rest.
	gen = c.generation()
	for i := range 4 {
		c.put(h(i), p, resource, epoch, epoch.Add(time.Duration(i+1)*time.Second), gen)
	}
	c.put(h(9), p, resource, epoch.Add(2*time.Second), epoch.Add(time.Minute), gen)
	assert.Len(t, c.entries, 3, "two expired entries evicted, one added")
	for i := 10; i < 12; i++ {
		c.put(h(i), p, resource, epoch, epoch.Add(time.Minute), gen)
	}
	assert.LessOrEqual(t, len(c.entries), 4)

	c.invalidateHash(h(9))
	_, _, ok = c.get(h(9), epoch)
	assert.False(t, ok)
	c.invalidateGrant("ogr_a")
	assert.Empty(t, c.entries)
	c.invalidateGrant("")

	off := newCache(-1, 10)
	off.put(h(0), p, resource, epoch, epoch.Add(time.Minute), off.generation())
	_, _, ok = off.get(h(0), epoch)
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
	f := newFixture(t)
	ctx := t.Context()
	client := f.register(t)
	ann := "sess-ann@example.test"
	decision := Decision{Request: authReq(client, "send:tx"), OrgID: string(f.orgA), Scopes: []string{"send:tx"}}

	noRand := f.with(t, func(d *Deps, _ *Config) { d.Rand = errReader{} })
	_, err := noRand.Authorize(ctx, f.c, ann, decision)
	require.Error(t, err)
	_, err = noRand.exchange(ctx, f.c, client, TokenRequest{Code: f.code(t, client, f.ann, f.orgA, model.ScopeSendTx), RedirectURI: redirect, CodeVerifier: verifier})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	tok := f.tokens(t, client, f.ann, f.orgA, model.ScopeSendTx)
	_, err = noRand.refresh(ctx, f.c, client, TokenRequest{RefreshToken: tok.RefreshToken})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, err = f.refresh(client, tok.RefreshToken)
	require.NoError(t, err, "a failed rotation rolls back")

	noIDs := f.with(t, func(d *Deps, _ *Config) { d.IDs = failIDs{} })
	_, err = noIDs.RegisterClient(ctx, f.c, Registration{RedirectURIs: []string{redirect}})
	require.Error(t, err)
	_, err = noIDs.Authorize(ctx, f.c, ann, decision)
	require.Error(t, err)

	noTx := f.with(t, func(d *Deps, _ *Config) { d.Tx = failTx{} })
	_, err = noTx.Authorize(ctx, f.c, ann, decision)
	require.ErrorContains(t, err, "tx down", "consent is strictly audited")
	consent, err := noTx.StartAuthorization(ctx, f.c, ann, authReq(client, ""))
	require.NoError(t, err)
	assert.Empty(t, consent.Orgs[0].Name, "a missing organization name does not block consent")
	_, err = noTx.Token(ctx, f.c, TokenRequest{
		GrantType: GrantAuthorizationCode, ClientID: string(client.ID),
		Code: f.code(t, client, f.ann, f.orgA, model.ScopeSendTx), RedirectURI: redirect, CodeVerifier: verifier,
	})
	require.NoError(t, err, "token audit is best effort")
	assert.Contains(t, f.logs.String(), "oauth audit failed")
	grants, err := f.svc.ListGrants(ctx, ann)
	require.NoError(t, err)
	require.ErrorContains(t, noTx.RevokeGrant(ctx, f.c, ann, string(grants[0].ID)), "tx down")

	noLimiter := f.with(t, func(d *Deps, _ *Config) { d.Limiter = failLimiter{} })
	_, err = noLimiter.RegisterClient(ctx, f.c, Registration{RedirectURIs: []string{redirect}})
	require.ErrorIs(t, err, model.ErrUnavailable)

	noMembers := f.with(t, func(d *Deps, _ *Config) { d.Members = failMembers{f.ident} })
	_, err = noMembers.StartAuthorization(ctx, f.c, ann, authReq(client, ""))
	require.ErrorContains(t, err, "members down")
	_, err = noMembers.Authorize(ctx, f.c, ann, decision)
	require.ErrorContains(t, err, "members down")
	_, err = noMembers.exchange(ctx, f.c, client, TokenRequest{Code: f.code(t, client, f.ann, f.orgA, model.ScopeSendTx), RedirectURI: redirect, CodeVerifier: verifier})
	require.ErrorContains(t, err, "members down")
	_, err = noMembers.AuthenticateAccessToken(ctx, tok.AccessToken+"", resource)
	require.Error(t, err)
	_, err = noMembers.RegisterClient(ctx, identity.Client{}, Registration{RedirectURIs: []string{redirect}})
	require.NoError(t, err, "the identity trail is best effort")
	assert.Contains(t, f.logs.String(), "oauth identity trail failed")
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
