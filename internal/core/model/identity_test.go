package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIdentityIDs(t *testing.T) {
	t.Parallel()
	uuid := UUID{1, 2, 3}
	for _, tc := range []struct {
		name  string
		id    string
		parse func(string) (string, error)
		uuid  func(string) (UUID, error)
	}{
		{
			"user", string(NewUserID(uuid)), func(s string) (string, error) { v, err := ParseUserID(s); return string(v), err },
			func(s string) (UUID, error) { return UserID(s).UUID() },
		},
		{
			"session", string(NewSessionID(uuid)), func(s string) (string, error) { v, err := ParseSessionID(s); return string(v), err },
			func(s string) (UUID, error) { return SessionID(s).UUID() },
		},
		{
			"invitation", string(NewInvitationID(uuid)), func(s string) (string, error) { v, err := ParseInvitationID(s); return string(v), err },
			func(s string) (UUID, error) { return InvitationID(s).UUID() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.parse(tc.id)
			require.NoError(t, err)
			assert.Equal(t, tc.id, got)
			back, err := tc.uuid(tc.id)
			require.NoError(t, err)
			assert.Equal(t, uuid, back)
			_, err = tc.parse("org_" + tc.id[4:])
			require.ErrorIs(t, err, ErrInvalid)
		})
	}
}

func TestRoleMatrix(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []Role{RoleOwner, RoleAdmin, RoleDeveloper, RoleMarketer, RoleMailboxUser}, Roles())
	for _, r := range Roles() {
		assert.True(t, r.Valid(), r)
		for _, s := range r.Scopes() {
			assert.True(t, s.Valid(), "%s grants unknown scope %s", r, s)
		}
	}
	assert.ElementsMatch(t, AllScopes(), RoleOwner.Scopes())
	assert.ElementsMatch(t, AllScopes(), RoleAdmin.Scopes())
	assert.True(t, RoleDeveloper.Can(ScopeSendTx))
	assert.False(t, RoleDeveloper.Can(ScopeSendMkt))
	assert.False(t, RoleDeveloper.Can(ScopeMemberWrite))
	assert.True(t, RoleMarketer.Can(ScopeSendMkt))
	assert.False(t, RoleMarketer.Can(ScopeCredentialWrite))
	assert.True(t, RoleDeveloper.Can(ScopeUsageRead), "usage is readable like analytics")
	assert.True(t, RoleMarketer.Can(ScopeUsageRead), "usage is readable like analytics")
	assert.False(t, RoleMailboxUser.Can(ScopeUsageRead))
	assert.Equal(t, []Scope{ScopeMailSearch, ScopeMailRead, ScopeMailDraft}, RoleMailboxUser.Scopes())
	assert.False(t, Role("god").Valid())
	assert.Empty(t, Role("god").Scopes())

	scopes := RoleDeveloper.Scopes()
	scopes[0] = "mutated"
	assert.Equal(t, ScopeSendTx, RoleDeveloper.Scopes()[0], "Scopes returns a copy")

	r, err := ParseRole("admin")
	require.NoError(t, err)
	assert.Equal(t, RoleAdmin, r)
	_, err = ParseRole("root")
	require.ErrorIs(t, err, ErrInvalid)
}

func TestRoleCanManage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		actor, target Role
		want          bool
	}{
		{RoleOwner, RoleOwner, true},
		{RoleOwner, RoleAdmin, true},
		{RoleOwner, RoleMailboxUser, true},
		{RoleAdmin, RoleOwner, false},
		{RoleAdmin, RoleAdmin, true},
		{RoleAdmin, RoleDeveloper, true},
		{RoleDeveloper, RoleDeveloper, false},
		{RoleDeveloper, RoleMailboxUser, false},
		{RoleMarketer, RoleMailboxUser, false},
		{RoleMailboxUser, RoleMailboxUser, false},
		{RoleOwner, "god", false},
		{"god", RoleMailboxUser, false},
	} {
		assert.Equal(t, tc.want, tc.actor.CanManage(tc.target), "%s manages %s", tc.actor, tc.target)
	}
}

func TestMembershipPrincipal(t *testing.T) {
	t.Parallel()
	m := Membership{OrgID: "org_x", UserID: "usr_x", Role: RoleMarketer}
	p := m.Principal()
	assert.Equal(t, OrgID("org_x"), p.OrgID)
	assert.Empty(t, p.CredentialID)
	assert.Equal(t, CredentialSession, p.Kind)
	assert.Equal(t, "usr_x", p.ActorID(), "the member is the actor, not a key")
	assert.True(t, p.HasScope(ScopeSendMkt))
	assert.False(t, p.HasScope(ScopeSendTx))
}

func TestIdentityLifetimes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := Session{IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(2 * time.Hour)}
	assert.True(t, s.Live(now))
	assert.False(t, s.Live(now.Add(time.Hour)), "idle expiry is exclusive")
	s.IdleExpiresAt = now.Add(3 * time.Hour)
	assert.False(t, s.Live(now.Add(2*time.Hour)), "absolute expiry")
	s.RevokedAt = now
	assert.False(t, s.Live(now))

	tok := IdentityToken{ExpiresAt: now.Add(time.Minute)}
	assert.True(t, tok.Usable(now))
	assert.False(t, tok.Usable(now.Add(time.Minute)))
	tok.UsedAt = now
	assert.False(t, tok.Usable(now))

	inv := Invitation{ExpiresAt: now.Add(time.Minute)}
	assert.True(t, inv.Pending(now))
	assert.False(t, inv.Pending(now.Add(time.Minute)))
	inv.RevokedAt = now
	assert.False(t, inv.Pending(now))
	inv = Invitation{ExpiresAt: now.Add(time.Minute), AcceptedAt: now}
	assert.False(t, inv.Pending(now))

	for _, p := range []TokenPurpose{TokenEmailVerify, TokenPasswordReset, TokenMFALogin} {
		assert.True(t, p.Valid())
	}
	assert.False(t, TokenPurpose("x").Valid())

	u := User{}
	assert.False(t, u.EmailVerified())
	assert.False(t, u.TOTPEnabled())
	u.EmailVerifiedAt, u.TOTPEnabledAt = now, now
	assert.True(t, u.EmailVerified())
	assert.False(t, u.TOTPEnabled(), "enabled without a secret is off")
	u.TOTPSealed = []byte{1}
	assert.True(t, u.TOTPEnabled())
}
