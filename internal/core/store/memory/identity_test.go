package memory_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/memory"
)

func TestIdentityContract(t *testing.T) {
	t.Parallel()
	porttest.RunIdentityStoreSuite(t, func(*testing.T) (ports.IdentityStore, ports.Stores) {
		s := memory.New()
		return memory.NewIdentity(s.Stores().Organizations), s.Stores()
	})
}

func TestIdentityCanceledContext(t *testing.T) {
	t.Parallel()
	store := memory.NewIdentity(nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.Ping(ctx), context.Canceled)
	require.NoError(t, store.Ping(t.Context()))
	now := time.Now()
	userID := model.UserID("usr_x")
	for name, call := range map[string]func() error{
		"get user":    func() error { _, err := store.GetUser(ctx, userID); return err },
		"by email":    func() error { _, err := store.GetUserByEmail(ctx, "a@b.c"); return err },
		"create":      func() error { return store.CreateUser(ctx, model.User{ID: userID, Email: "a@b.c", CreatedAt: now}) },
		"verify":      func() error { return store.MarkEmailVerified(ctx, userID, now) },
		"recovery":    func() error { return store.UseRecoveryCode(ctx, userID, nil, now) },
		"count codes": func() error { _, err := store.CountRecoveryCodes(ctx, userID); return err },
		"session":     func() error { _, err := store.GetSessionByTokenHash(ctx, nil); return err },
		"touch":       func() error { return store.TouchSession(ctx, "", now, now) },
		"list ses":    func() error { _, err := store.ListSessions(ctx, userID, now); return err },
		"revoke":      func() error { return store.RevokeSession(ctx, userID, "", now) },
		"revoke all":  func() error { _, err := store.RevokeUserSessions(ctx, userID, now); return err },
		"get token":   func() error { _, err := store.GetToken(ctx, model.TokenMFALogin, nil, now); return err },
		"consume":     func() error { _, err := store.ConsumeToken(ctx, model.TokenMFALogin, nil, now); return err },
		"membership":  func() error { _, err := store.GetMembership(ctx, "", userID); return err },
		"memberships": func() error { _, err := store.ListUserMemberships(ctx, userID); return err },
		"members":     func() error { _, err := store.ListMembers(ctx, "", model.PageRequest{}); return err },
		"set role":    func() error { _, err := store.SetMemberRole(ctx, "", userID, userID, model.RoleAdmin); return err },
		"remove":      func() error { return store.RemoveMember(ctx, "", userID, userID) },
		"invitations": func() error { _, err := store.ListInvitations(ctx, "", now); return err },
		"revoke inv":  func() error { return store.RevokeInvitation(ctx, "", "", now) },
		"accept":      func() error { _, err := store.AcceptInvitation(ctx, nil, userID, "", now); return err },
		"events":      func() error { _, err := store.ListIdentityEvents(ctx, userID, model.PageRequest{}); return err },
	} {
		require.ErrorIs(t, call(), context.Canceled, name)
	}
}

func TestIdentityCreateOrganizationNeedsOrganizations(t *testing.T) {
	t.Parallel()
	now := time.Now()
	org := model.Organization{ID: model.NewOrgID(model.UUID{1}), Slug: "acme", Name: "Acme", CreatedAt: now}
	owner := model.Membership{OrgID: org.ID, UserID: "usr_x", Role: model.RoleOwner, CreatedAt: now}
	require.ErrorIs(t, memory.NewIdentity(nil).CreateOrganization(t.Context(), org, owner), model.ErrUnavailable)

	s := memory.New()
	id := memory.NewIdentity(s.Stores().Organizations)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, id.CreateOrganization(ctx, org, owner), context.Canceled)
}
