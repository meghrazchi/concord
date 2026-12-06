package identity

import (
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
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

func TestCreateOrganization(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, u := f.signup(t, "owner@example.com")
	org := f.org(t, tok, "acme")

	list, err := f.svc.ListMemberships(ctx, tok)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, org, list[0].OrgID)

	audit, err := f.mem.Stores().Audit.ListAudit(ctx, org, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, audit.Items, 1)
	assert.Equal(t, "org.create", audit.Items[0].Action)
	assert.Equal(t, string(u.ID), audit.Items[0].ActorID)

	_, _, err = f.svc.CreateOrganization(ctx, f.c, tok, "acme", "Again")
	require.ErrorIs(t, err, model.ErrConflict, "slugs are unique")
	_, _, err = f.svc.CreateOrganization(ctx, f.c, tok, "x", "Bad slug")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = f.svc.CreateOrganization(ctx, f.c, tok, "good-slug", "  ")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = f.svc.CreateOrganization(ctx, f.c, tok, "good-slug", strings.Repeat("n", 101))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = f.svc.CreateOrganization(ctx, f.c, "bad", "good-slug", "Name")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.ListMemberships(ctx, "bad")
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	require.NoError(t, f.svc.SignUp(ctx, f.c, "unverified@example.com", pw))
	res, err := f.svc.Login(ctx, f.c, "unverified@example.com", pw)
	require.NoError(t, err)
	_, _, err = f.svc.CreateOrganization(ctx, f.c, res.Session.Token, "other-org", "Other")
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
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "owner@example.com")
	for i, method := range []string{"ListUserMemberships", "CreateOrganization", "AppendIdentityEvent"} {
		f.store.set(method, errBoom)
		_, _, err := f.svc.CreateOrganization(ctx, f.c, tok, "org-"+string(rune('a'+i))+"-x", "Org")
		require.ErrorIs(t, err, errBoom, method)
		f.store.set(method, nil)
	}
	f.store.set("ListUserMemberships", nil)
	_, _, err := f.with(t, func(d *Deps) { d.IDs = &failAfter{IDGenerator: d.IDs, n: 0} }).CreateOrganization(ctx, f.c, tok, "org-z-x", "Org")
	require.ErrorIs(t, err, errBoom)
	_, _, err = f.with(t, func(d *Deps) { d.Limiter = failLimiter{} }).CreateOrganization(ctx, f.c, tok, "org-y-x", "Org")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, _, err = f.with(t, func(d *Deps) { d.Tx = failTx{} }).CreateOrganization(ctx, f.c, tok, "org-w-x", "Org")
	require.ErrorIs(t, err, errBoom, "the organization audit log is written")
}

// Regression: the organization and its owner are one store write, so a
// failed creation leaves no ownerless organization holding the slug.
func TestCreateOrganizationIsAtomic(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, u := f.signup(t, "owner@example.com")
	f.store.set("CreateOrganization", errBoom)
	_, _, err := f.svc.CreateOrganization(ctx, f.c, tok, "acme", "Acme")
	require.ErrorIs(t, err, errBoom)
	f.store.set("CreateOrganization", nil)
	mine, err := f.store.ListUserMemberships(ctx, u.ID)
	require.NoError(t, err)
	assert.Empty(t, mine)
	o, m, err := f.svc.CreateOrganization(ctx, f.c, tok, "acme", "Acme")
	require.NoError(t, err, "the slug is still free")
	assert.Equal(t, model.RoleOwner, m.Role)
	got, err := f.store.GetMembership(ctx, o.ID, u.ID)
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
	f := newFixture(t)
	ctx := t.Context()
	owner, _ := f.signup(t, "owner@example.com")
	org := f.org(t, owner, "acme")
	admin, adminU := f.join(t, owner, org, "admin@example.com", model.RoleAdmin)
	dev, devU := f.join(t, owner, org, "dev@example.com", model.RoleDeveloper)
	mbx, mbxU := f.join(t, owner, org, "mbx@example.com", model.RoleMailboxUser)

	page, err := f.svc.ListMembers(ctx, dev, org, model.PageRequest{})
	require.NoError(t, err, "developers read members")
	assert.Len(t, page.Items, 4)
	_, err = f.svc.ListMembers(ctx, mbx, org, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied, "mailbox users do not")

	_, err = f.svc.UpdateMemberRole(ctx, f.c, dev, org, mbxU.ID, model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "developers lack member:write")
	_, err = f.svc.CreateInvitation(ctx, f.c, dev, org, "x@example.com", model.RoleMailboxUser)
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	m, err := f.svc.UpdateMemberRole(ctx, f.c, admin, org, devU.ID, model.RoleMarketer)
	require.NoError(t, err, "admins manage lower roles")
	assert.Equal(t, model.RoleMarketer, m.Role)
	_, err = f.svc.UpdateMemberRole(ctx, f.c, admin, org, mbxU.ID, model.RoleOwner)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "only owners make owners")
	_, err = f.svc.CreateInvitation(ctx, f.c, admin, org, "x@example.com", model.RoleOwner)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	owners, err := f.store.ListMembers(ctx, org, model.PageRequest{})
	require.NoError(t, err)
	var ownerID model.UserID
	for _, x := range owners.Items {
		if x.Role == model.RoleOwner {
			ownerID = x.UserID
		}
	}
	_, err = f.svc.UpdateMemberRole(ctx, f.c, admin, org, ownerID, model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "admins do not touch owners")
	require.ErrorIs(t, f.svc.RemoveMember(ctx, f.c, admin, org, ownerID), model.ErrPermissionDenied)

	_, err = f.svc.UpdateMemberRole(ctx, f.c, owner, org, ownerID, model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrConflict, "the last owner stays")
	_, err = f.svc.UpdateMemberRole(ctx, f.c, owner, org, adminU.ID, model.RoleOwner)
	require.NoError(t, err)
	_, err = f.svc.UpdateMemberRole(ctx, f.c, owner, org, adminU.ID, "superuser")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.UpdateMemberRole(ctx, f.c, owner, org, "not-a-user", model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrNotFound)

	require.NoError(t, f.svc.RemoveMember(ctx, f.c, owner, org, devU.ID))
	require.NoError(t, f.svc.RemoveMember(ctx, f.c, mbx, org, mbxU.ID), "anyone may leave")
	_, err = f.svc.ListMembers(ctx, mbx, org, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound, "a former member sees nothing")
	require.ErrorIs(t, f.svc.RemoveMember(ctx, f.c, mbx, org, mbxU.ID), model.ErrNotFound)

	audit, err := f.mem.Stores().Audit.ListAudit(ctx, org, model.PageRequest{Size: 100})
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
	f := newFixture(t)
	ctx := t.Context()
	a, _ := f.signup(t, "a@example.com")
	b, bu := f.signup(t, "b@example.com")
	orgA := f.org(t, a, "org-a")
	orgB := f.org(t, b, "org-b")

	_, err := f.svc.ListMembers(ctx, a, orgB, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound, "A cannot read B's members")
	_, err = f.svc.ListInvitations(ctx, a, orgB)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = f.svc.CreateInvitation(ctx, f.c, a, orgB, "a@example.com", model.RoleOwner)
	require.ErrorIs(t, err, model.ErrNotFound, "A cannot invite itself into B")
	_, err = f.svc.UpdateMemberRole(ctx, f.c, a, orgB, bu.ID, model.RoleMailboxUser)
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, f.svc.RemoveMember(ctx, f.c, a, orgB, bu.ID), model.ErrNotFound)
	_, err = f.svc.UpdateMemberRole(ctx, f.c, a, orgA, bu.ID, model.RoleMailboxUser)
	require.ErrorIs(t, err, model.ErrNotFound, "B is not a member of A")
	_, err = f.svc.ListMembers(ctx, a, "garbage", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = f.svc.Authorize(ctx, a, orgA, model.ScopeSendTx)
	require.NoError(t, err)
}

func TestInvitations(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner, _ := f.signup(t, "owner@example.com")
	org := f.org(t, owner, "acme")

	inv, err := f.svc.CreateInvitation(ctx, f.c, owner, org, "New@Example.com", model.RoleDeveloper)
	require.NoError(t, err)
	assert.Nil(t, inv.TokenHash, "the hash is not returned")
	m := f.mail.last(t, "New@example.com")
	assert.Contains(t, m.Text, "/accept-invitation#token=cinv_")
	assert.NotContains(t, m.Subject+m.Text, "acme", "no inviter-controlled text in platform mail")
	invTok := tokenIn(t, m)

	list, err := f.svc.ListInvitations(ctx, owner, org)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Nil(t, list[0].TokenHash)

	// Someone else cannot use it, even with the token.
	other, _ := f.signup(t, "other@example.com")
	_, err = f.svc.AcceptInvitation(ctx, f.c, other, invTok)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = f.svc.AcceptInvitation(ctx, f.c, other, "garbage")
	require.ErrorIs(t, err, model.ErrNotFound)

	// An unverified invitee must confirm first.
	require.NoError(t, f.svc.SignUp(ctx, f.c, "new@example.com", pw))
	res, err := f.svc.Login(ctx, f.c, "new@example.com", pw)
	require.NoError(t, err)
	_, err = f.svc.AcceptInvitation(ctx, f.c, res.Session.Token, invTok)
	requireReason(t, err, reason.UnauthorizedScope)
	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, tokenIn(t, f.mail.last(t, "new@example.com"))))
	res, err = f.svc.Login(ctx, f.c, "new@example.com", pw)
	require.NoError(t, err)
	joined, err := f.svc.AcceptInvitation(ctx, f.c, res.Session.Token, invTok)
	require.NoError(t, err)
	assert.Equal(t, model.RoleDeveloper, joined.Role)
	_, err = f.svc.AcceptInvitation(ctx, f.c, res.Session.Token, invTok)
	require.ErrorIs(t, err, model.ErrNotFound, "single use")
	_, err = f.svc.AcceptInvitation(ctx, f.c, "bad", invTok)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	inv, err = f.svc.CreateInvitation(ctx, f.c, owner, org, "later@example.com", model.RoleMarketer)
	require.NoError(t, err)
	require.NoError(t, f.svc.RevokeInvitation(ctx, f.c, owner, org, inv.ID))
	later, _ := f.signup(t, "later@example.com")
	_, err = f.svc.AcceptInvitation(ctx, f.c, later, tokenIn(t, f.mail.last(t, "later@example.com")))
	require.Error(t, err)
	require.ErrorIs(t, f.svc.RevokeInvitation(ctx, f.c, owner, org, inv.ID), model.ErrNotFound)
	require.ErrorIs(t, f.svc.RevokeInvitation(ctx, f.c, later, org, inv.ID), model.ErrNotFound)

	_, err = f.svc.CreateInvitation(ctx, f.c, owner, org, "bad", model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.CreateInvitation(ctx, f.c, owner, org, "x@example.com", "boss")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestInvitationLimitsAndFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner, _ := f.signup(t, "owner@example.com")
	org := f.org(t, owner, "acme")
	for _, method := range []string{"ListInvitations", "CreateInvitation"} {
		f.store.set(method, errBoom)
		_, err := f.svc.CreateInvitation(ctx, f.c, owner, org, "x@example.com", model.RoleMarketer)
		require.ErrorIs(t, err, errBoom, method)
		_, err = f.svc.ListInvitations(ctx, owner, org)
		if method == "ListInvitations" {
			require.ErrorIs(t, err, errBoom)
		}
		f.store.set(method, nil)
	}
	_, err := f.with(t, func(d *Deps) { d.Rand = emptyRandAfter() }).CreateInvitation(ctx, f.c, owner, org, "x@example.com", model.RoleMarketer)
	require.ErrorIs(t, err, errBoom)
	_, err = f.with(t, func(d *Deps) { d.IDs = &failAfter{IDGenerator: d.IDs, n: 0} }).CreateInvitation(ctx, f.c, owner, org, "x@example.com", model.RoleMarketer)
	require.ErrorIs(t, err, errBoom)
	_, err = f.with(t, func(d *Deps) { d.Limiter = failLimiter{} }).CreateInvitation(ctx, f.c, owner, org, "x@example.com", model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrUnavailable)
	f.store.set("RevokeInvitation", errBoom)
	require.ErrorIs(t, f.svc.RevokeInvitation(ctx, f.c, owner, org, "inv_x"), errBoom)
	f.store.set("RevokeInvitation", nil)

	cur, err := f.svc.Authenticate(ctx, owner)
	require.NoError(t, err)
	pending, err := f.store.ListInvitations(ctx, org, f.clk.Now())
	require.NoError(t, err)
	for i := len(pending); i < ports.MaxPendingInvitations; i++ {
		uu, err := f.deps.IDs.NewUUID()
		require.NoError(t, err)
		_, hash, err := NewToken(KindInvitation, rand.Reader)
		require.NoError(t, err)
		require.NoError(t, f.store.CreateInvitation(ctx, model.Invitation{
			ID: model.NewInvitationID(uu), OrgID: org, Email: "p" + strings.Repeat("x", i) + "@example.com", Role: model.RoleMarketer,
			TokenHash: hash, InvitedBy: cur.User.ID, CreatedAt: f.clk.Now(), ExpiresAt: f.clk.Now().Add(time.Hour),
		}))
	}
	_, err = f.svc.CreateInvitation(ctx, f.c, owner, org, "over@example.com", model.RoleMarketer)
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
	f := newFixture(t)
	ctx := t.Context()
	owner, _ := f.signup(t, "owner@example.com")
	org := f.org(t, owner, "acme")
	_, dev := f.join(t, owner, org, "dev@example.com", model.RoleDeveloper)

	f.store.set("GetMembership", errBoom)
	_, err := f.svc.ListMembers(ctx, owner, org, model.PageRequest{})
	require.ErrorIs(t, err, errBoom)
	f.store.set("GetMembership", nil)
	f.store.set("ListMembers", errBoom)
	_, err = f.svc.ListMembers(ctx, owner, org, model.PageRequest{})
	require.ErrorIs(t, err, errBoom)
	f.store.set("ListMembers", nil)
	f.store.set("ListUserMemberships", errBoom)
	_, err = f.svc.ListMemberships(ctx, owner)
	require.ErrorIs(t, err, errBoom)
	f.store.set("ListUserMemberships", nil)
	f.store.set("SetMemberRole", errBoom)
	_, err = f.svc.UpdateMemberRole(ctx, f.c, owner, org, dev.ID, model.RoleMarketer)
	require.ErrorIs(t, err, errBoom)
	f.store.set("SetMemberRole", nil)
	f.store.set("RemoveMember", errBoom)
	require.ErrorIs(t, f.svc.RemoveMember(ctx, f.c, owner, org, dev.ID), errBoom)
	f.store.set("RemoveMember", nil)
	require.ErrorIs(t, f.svc.RemoveMember(ctx, f.c, "bad", org, dev.ID), model.ErrUnauthenticated)
	f.store.set("GetUser", errBoom)
	_, err = f.svc.Authorize(ctx, owner, org, model.ScopeMemberRead)
	require.ErrorIs(t, err, errBoom)
	f.store.set("GetUser", nil)
	f.store.set("GetMembership", errBoom)
	require.ErrorIs(t, f.svc.RemoveMember(ctx, f.c, owner, org, dev.ID), errBoom)
	f.store.set("GetMembership", nil)
}
