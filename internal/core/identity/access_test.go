package identity

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// rules is an AccessRules source with one answer per organization.
type rules struct {
	byOrg map[model.OrgID]model.AccessRules
	err   error
}

func (r *rules) AccessRules(_ context.Context, org model.OrgID) (model.AccessRules, error) {
	return r.byOrg[org], r.err
}

// guarded is a fixture whose service reads rules, with an owner of one
// organization.
type guarded struct {
	*fixture
	rules *rules
	org   model.OrgID
	owner string
}

func newGuarded(t *testing.T) *guarded {
	t.Helper()
	f := newFixture(t)
	source := &rules{byOrg: map[model.OrgID]model.AccessRules{}}
	f.svc = f.with(t, func(d *Deps) { d.Access = source })
	owner, _ := f.signup(t, "owner@example.com")
	org, _, err := f.svc.CreateOrganization(t.Context(), f.c, owner, "acme", "Acme")
	require.NoError(t, err)
	return &guarded{fixture: f, rules: source, org: org.ID, owner: owner}
}

func (g *guarded) require(rule model.AccessRules) { g.rules.byOrg[g.org] = rule }

func TestASessionWithoutASecondFactorOnlyReachesEnrollment(t *testing.T) {
	t.Parallel()
	world := newGuarded(t)
	ctx := t.Context()
	world.require(model.AccessRules{RequireMFA: true})

	// Every door to the organization is shut.
	_, err := world.svc.ListMembers(ctx, world.owner, world.org, model.PageRequest{})
	requireReason(t, err, reason.MFARequired)
	_, err = world.svc.CreateInvitation(ctx, world.c, world.owner, world.org, "new@example.com", model.RoleDeveloper)
	requireReason(t, err, reason.MFARequired)
	_, err = world.svc.SessionPrincipal(ctx, world.owner, world.org)
	requireReason(t, err, reason.MFARequired)
	_, err = world.svc.SessionPrincipal(ctx, world.owner, "")
	requireReason(t, err, reason.MFARequired)
	memberships, err := world.svc.ListMemberships(ctx, world.owner)
	require.NoError(t, err)
	require.Len(t, memberships, 1)
	assert.Equal(t, string(reason.MFARequired), memberships[0].Restriction)

	// The account stays usable, so a factor can be enrolled.
	_, _, err = world.svc.ListSessions(ctx, world.owner)
	require.NoError(t, err)
	enrollment, err := world.svc.EnrollTOTP(ctx, world.c, world.owner, testPassword)
	require.NoError(t, err)
	secret, err := totpEncoding.DecodeString(enrollment.Secret)
	require.NoError(t, err)
	_, session, err := world.svc.ConfirmTOTP(ctx, world.c, world.owner, totpCode(secret, totpStep(world.clk.Now())))
	require.NoError(t, err)

	_, err = world.svc.ListMembers(ctx, session.Token, world.org, model.PageRequest{})
	require.NoError(t, err)
	memberships, err = world.svc.ListMemberships(ctx, session.Token)
	require.NoError(t, err)
	assert.Empty(t, memberships[0].Restriction)
}

func TestTheIPAllowlistBindsSessionsButLeavesOwnersAWayBack(t *testing.T) {
	t.Parallel()
	world := newGuarded(t)
	secret, _ := world.enableTOTP(t, world.owner)
	world.clk.Advance(totpPeriod * time.Second)
	res, err := world.svc.Login(t.Context(), world.c, "owner@example.com", testPassword)
	require.NoError(t, err)
	session, err := world.svc.LoginMFA(t.Context(), world.c, res.MFAToken, totpCode(secret, totpStep(world.clk.Now())), "")
	require.NoError(t, err)

	world.require(model.AccessRules{AllowedNetworks: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}})
	inside := clientip.With(t.Context(), "198.51.100.7")
	outside := clientip.With(t.Context(), "203.0.113.9")

	_, err = world.svc.ListMembers(inside, session.Token, world.org, model.PageRequest{})
	require.NoError(t, err)
	_, err = world.svc.ListMembers(outside, session.Token, world.org, model.PageRequest{})
	requireReason(t, err, reason.IPNotAllowed)
	_, err = world.svc.ListMembers(t.Context(), session.Token, world.org, model.PageRequest{})
	requireReason(t, err, reason.IPNotAllowed)

	principal, err := world.svc.SessionPrincipal(outside, session.Token, world.org)
	require.NoError(t, err)
	assert.Equal(t, []model.Scope{model.ScopeSettingsRead, model.ScopeSettingsWrite}, principal.Scopes)

	// Without a second factor there is no way back.
	_, err = world.svc.SessionPrincipal(outside, res.MFAToken, world.org)
	require.Error(t, err)
}

func TestMembersNeedSingleSignOnWhenItIsRequired(t *testing.T) {
	t.Parallel()
	world := newGuarded(t)
	ctx := t.Context()
	developer, user := world.signup(t, "dev@example.com")
	require.NoError(t, world.store.AddMembership(ctx, model.Membership{OrgID: world.org, UserID: user.ID, Role: model.RoleDeveloper, CreatedAt: epoch}))
	world.require(model.AccessRules{RequireSSO: true})

	_, err := world.svc.ListMembers(ctx, developer, world.org, model.PageRequest{})
	requireReason(t, err, reason.SSORequired)
	_, err = world.svc.ListMembers(ctx, world.owner, world.org, model.PageRequest{})
	require.NoError(t, err, "owners keep password sign-in")
}

func TestUnreadableRulesRefuseAccess(t *testing.T) {
	t.Parallel()
	world := newGuarded(t)
	world.rules.err = errBoom
	_, err := world.svc.ListMembers(t.Context(), world.owner, world.org, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = world.svc.SessionPrincipal(t.Context(), world.owner, world.org)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = world.svc.ListMemberships(t.Context(), world.owner)
	require.ErrorIs(t, err, model.ErrUnavailable)
}
