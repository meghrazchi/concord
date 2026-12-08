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
	s := memory.NewIdentity(nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.Ping(ctx), context.Canceled)
	require.NoError(t, s.Ping(t.Context()))
	now := time.Now()
	u := model.UserID("usr_x")
	for name, call := range map[string]func() error{
		"get user":    func() error { _, err := s.GetUser(ctx, u); return err },
		"by email":    func() error { _, err := s.GetUserByEmail(ctx, "a@b.c"); return err },
		"create":      func() error { return s.CreateUser(ctx, model.User{ID: u, Email: "a@b.c", CreatedAt: now}) },
		"verify":      func() error { return s.MarkEmailVerified(ctx, u, now) },
		"recovery":    func() error { return s.UseRecoveryCode(ctx, u, nil, now) },
		"count codes": func() error { _, err := s.CountRecoveryCodes(ctx, u); return err },
		"session":     func() error { _, err := s.GetSessionByTokenHash(ctx, nil); return err },
		"touch":       func() error { return s.TouchSession(ctx, "", now, now) },
		"list ses":    func() error { _, err := s.ListSessions(ctx, u, now); return err },
		"revoke":      func() error { return s.RevokeSession(ctx, u, "", now) },
		"revoke all":  func() error { _, err := s.RevokeUserSessions(ctx, u, now); return err },
		"get token":   func() error { _, err := s.GetToken(ctx, model.TokenMFALogin, nil, now); return err },
		"consume":     func() error { _, err := s.ConsumeToken(ctx, model.TokenMFALogin, nil, now); return err },
		"membership":  func() error { _, err := s.GetMembership(ctx, "", u); return err },
		"memberships": func() error { _, err := s.ListUserMemberships(ctx, u); return err },
		"members":     func() error { _, err := s.ListMembers(ctx, "", model.PageRequest{}); return err },
		"set role":    func() error { _, err := s.SetMemberRole(ctx, "", u, u, model.RoleAdmin); return err },
		"remove":      func() error { return s.RemoveMember(ctx, "", u, u) },
		"invitations": func() error { _, err := s.ListInvitations(ctx, "", now); return err },
		"revoke inv":  func() error { return s.RevokeInvitation(ctx, "", "", now) },
		"accept":      func() error { _, err := s.AcceptInvitation(ctx, nil, u, "", now); return err },
		"events":      func() error { _, err := s.ListIdentityEvents(ctx, u, model.PageRequest{}); return err },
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
