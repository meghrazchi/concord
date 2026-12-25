package identity

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// org creates an organization owned by the session's user.
func (f *fixture) org(t *testing.T, tok, slug string) model.OrgID {
	t.Helper()
	o, m, err := f.svc.CreateOrganization(t.Context(), f.c, tok, slug, "Org "+slug)
	require.NoError(t, err)
	assert.Equal(t, model.RoleOwner, m.Role)
	return o.ID
}

// join invites email to org with role and accepts as that user (signing
// them up first); it returns their session token and user.
func (f *fixture) join(t *testing.T, owner string, org model.OrgID, email string, role model.Role) (string, model.User) {
	t.Helper()
	ctx := t.Context()
	tok, u := f.signup(t, email)
	_, err := f.svc.CreateInvitation(ctx, f.c, owner, org, email, role)
	require.NoError(t, err)
	m, err := f.svc.AcceptInvitation(ctx, f.c, tok, tokenIn(t, f.mail.last(t, email)))
	require.NoError(t, err)
	assert.Equal(t, role, m.Role)
	return tok, u
}

// Signup applies the catalog's defaults (ADR-032 point 4): the default plan of
// plans.yaml and the creator as owner. A second signup with the same slug
// is refused and leaves the first organization as it was.
func TestCreateOrganizationAppliesTheSignupDefaults(t *testing.T) {
	t.Parallel()
	plans, err := plan.Default()
	require.NoError(t, err)
	fixture := newFixture(t)
	svc := fixture.with(t, func(d *Deps) { d.Plans = plans })
	tok, creator := fixture.signup(t, "owner@example.com")
	ctx := t.Context()

	var firstOrg model.Organization
	for attempt := range 2 {
		org, membership, err := svc.CreateOrganization(ctx, fixture.c, tok, "acme", "Acme")
		if attempt == 1 {
			require.ErrorIs(t, err, model.ErrConflict, "the same signup again changes nothing")
			continue
		}
		require.NoError(t, err)
		firstOrg = org
		assert.Equal(t, plans.DefaultName(), org.Plan)
		assert.Equal(t, model.TrustProbation, org.TrustTier)
		assert.Equal(t, model.RoleOwner, membership.Role)
	}
	stored, err := fixture.store.GetMembership(ctx, firstOrg.ID, creator.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RoleOwner, stored.Role)
	list, err := svc.ListMemberships(ctx, tok)
	require.NoError(t, err)
	assert.Len(t, list, 1, "one organization, one owner membership")
}

func TestCreateOrganization(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, owner := fixture.signup(t, "owner@example.com")
	org := fixture.org(t, tok, "acme")

	list, err := fixture.svc.ListMemberships(ctx, tok)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, org, list[0].OrgID)

	audit, err := fixture.mem.Stores().Audit.ListAudit(ctx, org, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, audit.Items, 1)
	assert.Equal(t, "org.create", audit.Items[0].Action)
	assert.Equal(t, string(owner.ID), audit.Items[0].ActorID)

	_, _, err = fixture.svc.CreateOrganization(ctx, fixture.c, tok, "acme", "Again")
	require.ErrorIs(t, err, model.ErrConflict, "slugs are unique")
	_, _, err = fixture.svc.CreateOrganization(ctx, fixture.c, tok, "x", "Bad slug")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = fixture.svc.CreateOrganization(ctx, fixture.c, tok, "good-slug", "  ")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = fixture.svc.CreateOrganization(ctx, fixture.c, tok, "good-slug", strings.Repeat("n", 101))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = fixture.svc.CreateOrganization(ctx, fixture.c, "bad", "good-slug", "Name")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fixture.svc.ListMemberships(ctx, "bad")
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "unverified@example.com", testPassword))
	res, err := fixture.svc.Login(ctx, fixture.c, "unverified@example.com", testPassword)
	require.NoError(t, err)
	_, _, err = fixture.svc.CreateOrganization(ctx, fixture.c, res.Session.Token, "other-org", "Other")
	requireReason(t, err, reason.UnauthorizedScope)
}

func TestCreateOrganizationLimits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "owner@example.com")
	for i := range limitCreateOrg.Limit {
		f.org(t, tok, "org-"+string(rune('a'+i))+"-x")
	}
	_, _, err := f.svc.CreateOrganization(ctx, f.c, tok, "one-more", "One more")
	requireReason(t, err, reason.RateLimited)
}

func TestCreateOrganizationFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "owner@example.com")
	for i, method := range []string{"ListUserMemberships", "CreateOrganization", "AppendIdentityEvent"} {
		fixture.store.set(method, errBoom)
		_, _, err := fixture.svc.CreateOrganization(ctx, fixture.c, tok, "org-"+string(rune('a'+i))+"-x", "Org")
		require.ErrorIs(t, err, errBoom, method)
		fixture.store.set(method, nil)
	}
	fixture.store.set("ListUserMemberships", nil)
	_, _, err := fixture.with(t, func(d *Deps) { d.IDs = &failAfter{IDGenerator: d.IDs, n: 0} }).CreateOrganization(ctx, fixture.c, tok, "org-z-x", "Org")
	require.ErrorIs(t, err, errBoom)
	_, _, err = fixture.with(t, func(d *Deps) { d.Limiter = failLimiter{} }).CreateOrganization(ctx, fixture.c, tok, "org-y-x", "Org")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, _, err = fixture.with(t, func(d *Deps) { d.Tx = failTx{} }).CreateOrganization(ctx, fixture.c, tok, "org-w-x", "Org")
	require.ErrorIs(t, err, errBoom, "the organization audit log is written")
}

// Regression: the organization and its owner are one store write, so a
// failed creation leaves no ownerless organization holding the slug.
func TestCreateOrganizationIsAtomic(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, owner := fixture.signup(t, "owner@example.com")
	fixture.store.set("CreateOrganization", errBoom)
	_, _, err := fixture.svc.CreateOrganization(ctx, fixture.c, tok, "acme", "Acme")
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("CreateOrganization", nil)
	mine, err := fixture.store.ListUserMemberships(ctx, owner.ID)
	require.NoError(t, err)
	assert.Empty(t, mine)
	o, m, err := fixture.svc.CreateOrganization(ctx, fixture.c, tok, "acme", "Acme")
	require.NoError(t, err, "the slug is still free")
	assert.Equal(t, model.RoleOwner, m.Role)
	got, err := fixture.store.GetMembership(ctx, o.ID, owner.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RoleOwner, got.Role)
}

func TestMembershipQuota(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, u := f.signup(t, "owner@example.com")
	for i := range ports.MaxUserMemberships {
		uu, err := f.deps.IDs.NewUUID()
		require.NoError(t, err)
		o := model.Organization{ID: model.NewOrgID(uu), Slug: "q-" + strings.ReplaceAll(uu.String(), "-", ""), Name: "Q", TrustTier: model.TrustProbation, CreatedAt: epoch}
		require.NoError(t, f.mem.Stores().Organizations.CreateOrganization(ctx, o), i)
		require.NoError(t, f.store.AddMembership(ctx, model.Membership{OrgID: o.ID, UserID: u.ID, Role: model.RoleOwner, CreatedAt: epoch}))
	}
	_, _, err := f.svc.CreateOrganization(ctx, f.c, tok, "too-many", "Too many")
	requireReason(t, err, reason.QuotaExceeded)
}

func TestRoleMatrixEnforced(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	owner, _ := fixture.signup(t, "owner@example.com")
	org := fixture.org(t, owner, "acme")
	admin, adminU := fixture.join(t, owner, org, "admin@example.com", model.RoleAdmin)
	dev, devU := fixture.join(t, owner, org, "dev@example.com", model.RoleDeveloper)
	mbx, mbxU := fixture.join(t, owner, org, "mbx@example.com", model.RoleMailboxUser)

	page, err := fixture.svc.ListMembers(ctx, dev, org, model.PageRequest{})
	require.NoError(t, err, "developers read members")
	assert.Len(t, page.Items, 4)
	_, err = fixture.svc.ListMembers(ctx, mbx, org, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied, "mailbox users do not")

	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, dev, org, mbxU.ID, model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "developers lack member:write")
	_, err = fixture.svc.CreateInvitation(ctx, fixture.c, dev, org, "x@example.com", model.RoleMailboxUser)
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	m, err := fixture.svc.UpdateMemberRole(ctx, fixture.c, admin, org, devU.ID, model.RoleMarketer)
	require.NoError(t, err, "admins manage lower roles")
	assert.Equal(t, model.RoleMarketer, m.Role)
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, admin, org, mbxU.ID, model.RoleOwner)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "only owners make owners")
	_, err = fixture.svc.CreateInvitation(ctx, fixture.c, admin, org, "x@example.com", model.RoleOwner)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	owners, err := fixture.store.ListMembers(ctx, org, model.PageRequest{})
	require.NoError(t, err)
	var ownerID model.UserID
	for _, x := range owners.Items {
		if x.Role == model.RoleOwner {
			ownerID = x.UserID
		}
	}
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, admin, org, ownerID, model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "admins do not touch owners")
	require.ErrorIs(t, fixture.svc.RemoveMember(ctx, fixture.c, admin, org, ownerID), model.ErrPermissionDenied)

	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, owner, org, ownerID, model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrConflict, "the last owner stays")
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, owner, org, adminU.ID, model.RoleOwner)
	require.NoError(t, err)
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, owner, org, adminU.ID, "superuser")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, owner, org, "not-a-user", model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrNotFound)

	require.NoError(t, fixture.svc.RemoveMember(ctx, fixture.c, owner, org, devU.ID))
	require.NoError(t, fixture.svc.RemoveMember(ctx, fixture.c, mbx, org, mbxU.ID), "anyone may leave")
	_, err = fixture.svc.ListMembers(ctx, mbx, org, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound, "a former member sees nothing")
	require.ErrorIs(t, fixture.svc.RemoveMember(ctx, fixture.c, mbx, org, mbxU.ID), model.ErrNotFound)

	audit, err := fixture.mem.Stores().Audit.ListAudit(ctx, org, model.PageRequest{Size: 100})
	require.NoError(t, err)
	actions := map[string]int{}
	for _, e := range audit.Items {
		actions[e.Action]++
	}
	assert.Equal(t, 3, actions["member.invite"])
	assert.Equal(t, 3, actions["member.join"])
	assert.Equal(t, 2, actions["member.role_change"])
	assert.Equal(t, 2, actions["member.remove"])
}

func TestTenantIsolation(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tokenA, _ := fixture.signup(t, "a@example.com")
	tokenB, userB := fixture.signup(t, "b@example.com")
	orgA := fixture.org(t, tokenA, "org-a")
	orgB := fixture.org(t, tokenB, "org-b")

	_, err := fixture.svc.ListMembers(ctx, tokenA, orgB, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound, "A cannot read B's members")
	_, err = fixture.svc.ListInvitations(ctx, tokenA, orgB)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fixture.svc.CreateInvitation(ctx, fixture.c, tokenA, orgB, "a@example.com", model.RoleOwner)
	require.ErrorIs(t, err, model.ErrNotFound, "A cannot invite itself into B")
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, tokenA, orgB, userB.ID, model.RoleMailboxUser)
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, fixture.svc.RemoveMember(ctx, fixture.c, tokenA, orgB, userB.ID), model.ErrNotFound)
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, tokenA, orgA, userB.ID, model.RoleMailboxUser)
	require.ErrorIs(t, err, model.ErrNotFound, "B is not a member of A")
	_, err = fixture.svc.ListMembers(ctx, tokenA, "garbage", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fixture.svc.Authorize(ctx, tokenA, orgA, model.ScopeSendTx)
	require.NoError(t, err)
}

func TestInvitations(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	owner, _ := fixture.signup(t, "owner@example.com")
	org := fixture.org(t, owner, "acme")

	inv, err := fixture.svc.CreateInvitation(ctx, fixture.c, owner, org, "New@Example.com", model.RoleDeveloper)
	require.NoError(t, err)
	assert.Nil(t, inv.TokenHash, "the hash is not returned")
	m := fixture.mail.last(t, "New@example.com")
	assert.Contains(t, m.Text, "/accept-invitation#token=cinv_")
	assert.NotContains(t, m.Subject+m.Text, "acme", "no inviter-controlled text in platform mail")
	invTok := tokenIn(t, m)

	list, err := fixture.svc.ListInvitations(ctx, owner, org)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Nil(t, list[0].TokenHash)

	// Someone else cannot use it, even with the token.
	other, _ := fixture.signup(t, "other@example.com")
	_, err = fixture.svc.AcceptInvitation(ctx, fixture.c, other, invTok)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fixture.svc.AcceptInvitation(ctx, fixture.c, other, "garbage")
	require.ErrorIs(t, err, model.ErrNotFound)

	// An unverified invitee must confirm first.
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "new@example.com", testPassword))
	res, err := fixture.svc.Login(ctx, fixture.c, "new@example.com", testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.AcceptInvitation(ctx, fixture.c, res.Session.Token, invTok)
	requireReason(t, err, reason.UnauthorizedScope)
	require.NoError(t, fixture.svc.VerifyEmail(ctx, fixture.c, tokenIn(t, fixture.mail.last(t, "new@example.com"))))
	res, err = fixture.svc.Login(ctx, fixture.c, "new@example.com", testPassword)
	require.NoError(t, err)
	joined, err := fixture.svc.AcceptInvitation(ctx, fixture.c, res.Session.Token, invTok)
	require.NoError(t, err)
	assert.Equal(t, model.RoleDeveloper, joined.Role)
	_, err = fixture.svc.AcceptInvitation(ctx, fixture.c, res.Session.Token, invTok)
	require.ErrorIs(t, err, model.ErrNotFound, "single use")
	_, err = fixture.svc.AcceptInvitation(ctx, fixture.c, "bad", invTok)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	inv, err = fixture.svc.CreateInvitation(ctx, fixture.c, owner, org, "later@example.com", model.RoleMarketer)
	require.NoError(t, err)
	require.NoError(t, fixture.svc.RevokeInvitation(ctx, fixture.c, owner, org, inv.ID))
	later, _ := fixture.signup(t, "later@example.com")
	_, err = fixture.svc.AcceptInvitation(ctx, fixture.c, later, tokenIn(t, fixture.mail.last(t, "later@example.com")))
	require.Error(t, err)
	require.ErrorIs(t, fixture.svc.RevokeInvitation(ctx, fixture.c, owner, org, inv.ID), model.ErrNotFound)
	require.ErrorIs(t, fixture.svc.RevokeInvitation(ctx, fixture.c, later, org, inv.ID), model.ErrNotFound)

	_, err = fixture.svc.CreateInvitation(ctx, fixture.c, owner, org, "bad", model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fixture.svc.CreateInvitation(ctx, fixture.c, owner, org, "x@example.com", "boss")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestInvitationLimitsAndFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	owner, _ := fixture.signup(t, "owner@example.com")
	org := fixture.org(t, owner, "acme")
	for _, method := range []string{"ListInvitations", "CreateInvitation"} {
		fixture.store.set(method, errBoom)
		_, err := fixture.svc.CreateInvitation(ctx, fixture.c, owner, org, "x@example.com", model.RoleMarketer)
		require.ErrorIs(t, err, errBoom, method)
		_, err = fixture.svc.ListInvitations(ctx, owner, org)
		if method == "ListInvitations" {
			require.ErrorIs(t, err, errBoom)
		}
		fixture.store.set(method, nil)
	}
	_, err := fixture.with(t, func(d *Deps) { d.Rand = emptyRandAfter() }).CreateInvitation(ctx, fixture.c, owner, org, "x@example.com", model.RoleMarketer)
	require.ErrorIs(t, err, errBoom)
	_, err = fixture.with(t, func(d *Deps) { d.IDs = &failAfter{IDGenerator: d.IDs, n: 0} }).CreateInvitation(ctx, fixture.c, owner, org, "x@example.com", model.RoleMarketer)
	require.ErrorIs(t, err, errBoom)
	_, err = fixture.with(t, func(d *Deps) { d.Limiter = failLimiter{} }).CreateInvitation(ctx, fixture.c, owner, org, "x@example.com", model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrUnavailable)
	fixture.store.set("RevokeInvitation", errBoom)
	require.ErrorIs(t, fixture.svc.RevokeInvitation(ctx, fixture.c, owner, org, "inv_x"), errBoom)
	fixture.store.set("RevokeInvitation", nil)

	cur, err := fixture.svc.Authenticate(ctx, owner)
	require.NoError(t, err)
	pending, err := fixture.store.ListInvitations(ctx, org, fixture.clk.Now())
	require.NoError(t, err)
	for i := len(pending); i < ports.MaxPendingInvitations; i++ {
		uu, err := fixture.deps.IDs.NewUUID()
		require.NoError(t, err)
		_, hash, err := NewToken(KindInvitation, rand.Reader)
		require.NoError(t, err)
		require.NoError(t, fixture.store.CreateInvitation(ctx, model.Invitation{
			ID: model.NewInvitationID(uu), OrgID: org, Email: "p" + strings.Repeat("x", i) + "@example.com", Role: model.RoleMarketer,
			TokenHash: hash, InvitedBy: cur.User.ID, CreatedAt: fixture.clk.Now(), ExpiresAt: fixture.clk.Now().Add(time.Hour),
		}))
	}
	_, err = fixture.svc.CreateInvitation(ctx, fixture.c, owner, org, "over@example.com", model.RoleMarketer)
	requireReason(t, err, reason.QuotaExceeded)
}

func TestInvitationRateLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner, _ := f.signup(t, "owner@example.com")
	org := f.org(t, owner, "acme")
	for i := range limitInviteOrg.Limit {
		inv, err := f.svc.CreateInvitation(ctx, f.c, owner, org, "p"+strings.Repeat("x", i)+"@example.com", model.RoleMarketer)
		require.NoError(t, err)
		require.NoError(t, f.svc.RevokeInvitation(ctx, f.c, owner, org, inv.ID))
	}
	_, err := f.svc.CreateInvitation(ctx, f.c, owner, org, "over@example.com", model.RoleMarketer)
	requireReason(t, err, reason.RateLimited)
}

func TestMemberStoreFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	owner, _ := fixture.signup(t, "owner@example.com")
	org := fixture.org(t, owner, "acme")
	_, dev := fixture.join(t, owner, org, "dev@example.com", model.RoleDeveloper)

	fixture.store.set("GetMembership", errBoom)
	_, err := fixture.svc.ListMembers(ctx, owner, org, model.PageRequest{})
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("GetMembership", nil)
	fixture.store.set("ListMembers", errBoom)
	_, err = fixture.svc.ListMembers(ctx, owner, org, model.PageRequest{})
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("ListMembers", nil)
	fixture.store.set("ListUserMemberships", errBoom)
	_, err = fixture.svc.ListMemberships(ctx, owner)
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("ListUserMemberships", nil)
	fixture.store.set("SetMemberRole", errBoom)
	_, err = fixture.svc.UpdateMemberRole(ctx, fixture.c, owner, org, dev.ID, model.RoleMarketer)
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("SetMemberRole", nil)
	fixture.store.set("RemoveMember", errBoom)
	require.ErrorIs(t, fixture.svc.RemoveMember(ctx, fixture.c, owner, org, dev.ID), errBoom)
	fixture.store.set("RemoveMember", nil)
	require.ErrorIs(t, fixture.svc.RemoveMember(ctx, fixture.c, "bad", org, dev.ID), model.ErrUnauthenticated)
	fixture.store.set("GetUser", errBoom)
	_, err = fixture.svc.Authorize(ctx, owner, org, model.ScopeMemberRead)
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("GetUser", nil)
	fixture.store.set("GetMembership", errBoom)
	require.ErrorIs(t, fixture.svc.RemoveMember(ctx, fixture.c, owner, org, dev.ID), errBoom)
	fixture.store.set("GetMembership", nil)
}

// SessionPrincipal is what lets the console's session call the REST API: the
// role's scopes, in an organization of the user's memberships, with the
// member as the actor.
func TestSessionPrincipal(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	ownerTok, _ := fixture.signup(t, "owner@example.com")
	acme := fixture.org(t, ownerTok, "acme")
	globex := fixture.org(t, ownerTok, "globex")
	devTok, dev := fixture.join(t, ownerTok, acme, "dev@example.com", model.RoleDeveloper)
	otherTok, _ := fixture.signup(t, "other@example.com")
	leaverTok, _ := fixture.join(t, ownerTok, acme, "leaver@example.com", model.RoleMarketer)

	t.Run("the role's scopes in the named organization", func(t *testing.T) {
		t.Parallel()
		p, err := fixture.svc.SessionPrincipal(ctx, devTok, acme)
		require.NoError(t, err)
		assert.Equal(t, acme, p.OrgID)
		assert.Equal(t, model.CredentialSession, p.Kind)
		assert.Equal(t, string(dev.ID), p.ActorID())
		assert.True(t, p.HasScope(model.ScopeDNSWrite))
		assert.False(t, p.HasScope(model.ScopeMemberWrite), "a developer does not manage members")
	})
	t.Run("one membership needs no organization", func(t *testing.T) {
		t.Parallel()
		p, err := fixture.svc.SessionPrincipal(ctx, devTok, "")
		require.NoError(t, err)
		assert.Equal(t, acme, p.OrgID)
	})
	t.Run("several memberships need a choice", func(t *testing.T) {
		t.Parallel()
		_, err := fixture.svc.SessionPrincipal(ctx, ownerTok, "")
		require.ErrorIs(t, err, model.ErrInvalid)
		p, err := fixture.svc.SessionPrincipal(ctx, ownerTok, globex)
		require.NoError(t, err)
		assert.Equal(t, globex, p.OrgID)
		assert.True(t, p.HasScope(model.ScopeMemberWrite))
	})
	t.Run("an organization the user is not a member of", func(t *testing.T) {
		t.Parallel()
		_, err := fixture.svc.SessionPrincipal(ctx, devTok, globex)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = fixture.svc.SessionPrincipal(ctx, otherTok, acme)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = fixture.svc.SessionPrincipal(ctx, devTok, "not-an-org")
		require.ErrorIs(t, err, model.ErrNotFound)
	})
	t.Run("a revoked or unknown session", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, fixture.svc.Logout(ctx, fixture.c, leaverTok))
		_, err := fixture.svc.SessionPrincipal(ctx, leaverTok, acme)
		require.ErrorIs(t, err, model.ErrUnauthenticated)
		_, err = fixture.svc.SessionPrincipal(ctx, "cses_unknown", acme)
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	})
}

// A new organization is announced once, after it is stored; a failing step
// (the billing provider is down) does not fail the signup.
func TestCreateOrganizationAnnouncesTheNewOrganization(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	var announced []model.OrgID
	svc := fixture.with(t, func(d *Deps) {
		d.OrgCreated = func(_ context.Context, orgID model.OrgID) error {
			announced = append(announced, orgID)
			return model.ErrUnavailable
		}
	})
	tok, _ := fixture.signup(t, "owner@example.com")

	org, _, err := svc.CreateOrganization(t.Context(), fixture.c, tok, "acme", "Acme")
	require.NoError(t, err)
	assert.Equal(t, []model.OrgID{org.ID}, announced)

	_, _, err = svc.CreateOrganization(t.Context(), fixture.c, tok, "acme", "Acme")
	require.ErrorIs(t, err, model.ErrConflict)
	assert.Len(t, announced, 1, "a refused signup announces nothing")
}
