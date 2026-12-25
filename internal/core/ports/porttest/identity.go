package porttest

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// IdentityFactory returns a fresh identity store and the tenant stores whose
// organizations it references (memberships and invitations need one).
type IdentityFactory func(t *testing.T) (ports.IdentityStore, ports.Stores)

// errOf drops a result and keeps the error (race callbacks).
func errOf[T any](_ T, err error) error { return err }

func hashOf(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func newUser(t *testing.T, id ports.IdentityStore) model.User {
	t.Helper()
	u := model.User{
		ID: model.NewUserID(newUUID(t)), Email: unique("User.") + "@Example.org",
		PasswordHash: unique("phc-"), CreatedAt: base,
	}
	require.NoError(t, id.CreateUser(t.Context(), u))
	return u
}

func newSession(t *testing.T, u model.User, n int) model.Session {
	t.Helper()
	return model.Session{
		ID: model.NewSessionID(newUUID(t)), UserID: u.ID, TokenHash: hashOf(unique("ses")),
		IP: "192.0.2.7", UserAgent: "test-agent", CreatedAt: at(n),
		IdleExpiresAt: at(n + 3600), AbsoluteExpiresAt: at(n + 7200),
	}
}

func newInvitation(t *testing.T, org model.OrgID, by model.UserID, email string, n int) model.Invitation {
	t.Helper()
	return model.Invitation{
		ID: model.NewInvitationID(newUUID(t)), OrgID: org, Email: email, Role: model.RoleDeveloper,
		TokenHash: hashOf(unique("inv")), InvitedBy: by, CreatedAt: at(n), ExpiresAt: at(n + 3600),
	}
}

// RunIdentityStoreSuite checks ports.IdentityStore.
func RunIdentityStoreSuite(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	t.Run("users", func(t *testing.T) { runIdentityUsers(t, newStore) })
	t.Run("totp and recovery codes", func(t *testing.T) { runIdentityTOTP(t, newStore) })
	t.Run("sessions", func(t *testing.T) { runIdentitySessions(t, newStore) })
	t.Run("tokens", func(t *testing.T) { runIdentityTokens(t, newStore) })
	t.Run("passkeys", func(t *testing.T) { runIdentityPasskeys(t, newStore) })
	t.Run("passkey challenges", func(t *testing.T) { runIdentityPasskeyChallenges(t, newStore) })
	t.Run("create organization", func(t *testing.T) { runIdentityCreateOrganization(t, newStore) })
	t.Run("memberships", func(t *testing.T) { runIdentityMembers(t, newStore) })
	t.Run("member actors", func(t *testing.T) { runIdentityMemberActors(t, newStore) })
	t.Run("invitations", func(t *testing.T) { runIdentityInvitations(t, newStore) })
	t.Run("events", func(t *testing.T) { runIdentityEvents(t, newStore) })
	t.Run("erase user", func(t *testing.T) { runIdentityEraseUser(t, newStore) })
}

func runIdentityEraseUser(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, tenants := newStore(t)
	org := newOrg(t, tenants).ID
	owner, leaving := newUser(t, store), newUser(t, store)
	require.NoError(t, store.AddMembership(ctx, model.Membership{OrgID: org, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: at(0)}))
	require.NoError(t, store.AddMembership(ctx, model.Membership{OrgID: org, UserID: leaving.ID, Role: model.RoleAdmin, CreatedAt: at(1)}))
	require.NoError(t, store.CreateSession(ctx, newSession(t, leaving, 0)))
	require.NoError(t, store.CreateInvitation(ctx, newInvitation(t, org, owner.ID, leaving.Email, 2)))
	placeholder := func(u model.User) string { return "erased-" + string(u.ID) + "@erased.invalid" }

	require.ErrorIs(t, store.EraseUser(ctx, owner.ID, placeholder(owner)), model.ErrConflict, "the last owner stays")
	_, err := store.GetMembership(ctx, org, owner.ID)
	require.NoError(t, err, "a refused erasure changes nothing")
	require.ErrorIs(t, store.EraseUser(ctx, leaving.ID, ""), model.ErrInvalid)
	require.ErrorIs(t, store.EraseUser(ctx, model.NewUserID(newUUID(t)), "gone@erased.invalid"), model.ErrNotFound)

	require.NoError(t, store.EraseUser(ctx, leaving.ID, placeholder(leaving)))
	erased, err := store.GetUser(ctx, leaving.ID)
	require.NoError(t, err)
	assert.Equal(t, placeholder(leaving), erased.Email)
	assert.Empty(t, erased.PasswordHash)
	_, err = store.GetUserByEmail(ctx, leaving.Email)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = store.GetMembership(ctx, org, leaving.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	sessions, err := store.ListSessions(ctx, leaving.ID, at(5))
	require.NoError(t, err)
	assert.Empty(t, sessions)
	invitations, err := store.ListInvitations(ctx, org, at(5))
	require.NoError(t, err)
	assert.Empty(t, invitations, "invitations to the address go with the account")
}

func runIdentityUsers(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	user := newUser(t, store)

	got, err := store.GetUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Equal(t, user.Email, got.Email)
	assert.Equal(t, user.PasswordHash, got.PasswordHash)
	assert.False(t, got.EmailVerified())
	assert.False(t, got.TOTPEnabled())
	sameTime(t, base, got.CreatedAt)

	byMail, err := store.GetUserByEmail(ctx, "user."+user.Email[len("User."):])
	require.NoError(t, err, "e-mail lookup is case-insensitive")
	assert.Equal(t, user.ID, byMail.ID)

	_, err = store.GetUser(ctx, model.NewUserID(newUUID(t)))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = store.GetUserByEmail(ctx, "nobody@example.org")
	require.ErrorIs(t, err, model.ErrNotFound)

	dup := user
	dup.ID = model.NewUserID(newUUID(t))
	dup.Email = "USER." + user.Email[len("User."):]
	require.ErrorIs(t, store.CreateUser(ctx, dup), model.ErrConflict, "same address in another case")
	require.ErrorIs(t, store.CreateUser(ctx, model.User{ID: dup.ID, CreatedAt: base}), model.ErrInvalid)
	require.ErrorIs(t, store.CreateUser(ctx, model.User{ID: dup.ID, Email: "x@example.org"}), model.ErrInvalid)

	require.NoError(t, store.MarkEmailVerified(ctx, user.ID, at(5)))
	require.NoError(t, store.MarkEmailVerified(ctx, user.ID, at(9)))
	got, err = store.GetUser(ctx, user.ID)
	require.NoError(t, err)
	sameTime(t, at(5), got.EmailVerifiedAt, "the first verification time is kept")
	require.ErrorIs(t, store.MarkEmailVerified(ctx, dup.ID, at(1)), model.ErrNotFound)

	// ChangePassword revokes every session and pending reset/MFA token.
	s1, s2 := newSession(t, user, 1), newSession(t, user, 2)
	require.NoError(t, store.CreateSession(ctx, s1))
	require.NoError(t, store.CreateSession(ctx, s2))
	reset := model.IdentityToken{Hash: hashOf(unique("rst")), UserID: user.ID, Purpose: model.TokenPasswordReset, CreatedAt: at(1), ExpiresAt: at(900)}
	verify := model.IdentityToken{Hash: hashOf(unique("ver")), UserID: user.ID, Purpose: model.TokenEmailVerify, CreatedAt: at(1), ExpiresAt: at(900)}
	require.NoError(t, store.CreateToken(ctx, reset))
	require.NoError(t, store.CreateToken(ctx, verify))
	require.NoError(t, store.ChangePassword(ctx, user.ID, "$argon2id$new", at(10)))
	got, err = store.GetUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Equal(t, "$argon2id$new", got.PasswordHash)
	sameTime(t, at(10), got.PasswordChangedAt)
	live, err := store.ListSessions(ctx, user.ID, at(11))
	require.NoError(t, err)
	assert.Empty(t, live, "every session is revoked")
	_, err = store.GetToken(ctx, model.TokenPasswordReset, reset.Hash, at(11))
	require.ErrorIs(t, err, model.ErrNotFound, "pending reset tokens are consumed")
	_, err = store.GetToken(ctx, model.TokenEmailVerify, verify.Hash, at(11))
	require.NoError(t, err, "verification tokens are not touched")
	require.ErrorIs(t, store.ChangePassword(ctx, user.ID, "", at(10)), model.ErrInvalid)
	require.ErrorIs(t, store.ChangePassword(ctx, user.ID, "h", time.Time{}), model.ErrInvalid)
	require.ErrorIs(t, store.ChangePassword(ctx, dup.ID, "h", at(10)), model.ErrNotFound)

	errs := race(raceCount, func(i int) error {
		return store.CreateUser(ctx, model.User{ID: model.NewUserID(newUUID(t)), Email: "racer@example.org", CreatedAt: at(i)})
	})
	exactlyOneWins(t, errs, model.ErrConflict)
}

func runIdentityTOTP(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	user := newUser(t, store)
	missing := model.NewUserID(newUUID(t))

	require.ErrorIs(t, store.EnableTOTP(ctx, user.ID, 1, at(1), nil), model.ErrConflict, "nothing pending")
	require.ErrorIs(t, store.PutPendingTOTP(ctx, user.ID, nil), model.ErrInvalid)
	require.ErrorIs(t, store.PutPendingTOTP(ctx, missing, []byte("x")), model.ErrNotFound)
	require.NoError(t, store.PutPendingTOTP(ctx, user.ID, []byte("sealed-1")))
	require.NoError(t, store.PutPendingTOTP(ctx, user.ID, []byte("sealed-2")), "a new enrollment replaces a pending one")
	got, err := store.GetUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Equal(t, []byte("sealed-2"), got.TOTPSealed)
	assert.False(t, got.TOTPEnabled())
	require.ErrorIs(t, store.AdvanceTOTPStep(ctx, user.ID, 5), model.ErrConflict, "not enabled yet")

	codes := [][]byte{hashOf("code-1"), hashOf("code-2")}
	require.ErrorIs(t, store.EnableTOTP(ctx, user.ID, 100, at(2), [][]byte{{1}}), model.ErrInvalid)
	require.ErrorIs(t, store.EnableTOTP(ctx, user.ID, 100, time.Time{}, codes), model.ErrInvalid)
	require.ErrorIs(t, store.EnableTOTP(ctx, missing, 100, at(2), codes), model.ErrNotFound)
	require.NoError(t, store.EnableTOTP(ctx, user.ID, 100, at(2), codes))
	got, err = store.GetUser(ctx, user.ID)
	require.NoError(t, err)
	assert.True(t, got.TOTPEnabled())
	assert.Equal(t, int64(100), got.TOTPLastStep)
	require.ErrorIs(t, store.EnableTOTP(ctx, user.ID, 100, at(2), codes), model.ErrConflict, "already enabled")
	require.ErrorIs(t, store.PutPendingTOTP(ctx, user.ID, []byte("x")), model.ErrConflict, "already enabled")

	require.ErrorIs(t, store.AdvanceTOTPStep(ctx, user.ID, 100), model.ErrConflict, "same step is a replay")
	require.ErrorIs(t, store.AdvanceTOTPStep(ctx, user.ID, 99), model.ErrConflict, "older step is a replay")
	require.ErrorIs(t, store.AdvanceTOTPStep(ctx, missing, 101), model.ErrNotFound)
	errs := race(raceCount, func(int) error { return store.AdvanceTOTPStep(ctx, user.ID, 101) })
	exactlyOneWins(t, errs, model.ErrConflict)

	n, err := store.CountRecoveryCodes(ctx, user.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	require.ErrorIs(t, store.UseRecoveryCode(ctx, user.ID, hashOf("code-x"), at(3)), model.ErrNotFound)
	other := newUser(t, store)
	require.ErrorIs(t, store.UseRecoveryCode(ctx, other.ID, codes[0], at(3)), model.ErrNotFound, "another user's code")
	errs = race(raceCount, func(int) error { return store.UseRecoveryCode(ctx, user.ID, codes[0], at(3)) })
	exactlyOneWins(t, errs, model.ErrNotFound)
	n, err = store.CountRecoveryCodes(ctx, user.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	require.NoError(t, store.DisableTOTP(ctx, user.ID))
	got, err = store.GetUser(ctx, user.ID)
	require.NoError(t, err)
	assert.False(t, got.TOTPEnabled())
	assert.Empty(t, got.TOTPSealed)
	assert.Zero(t, got.TOTPLastStep)
	n, err = store.CountRecoveryCodes(ctx, user.ID)
	require.NoError(t, err)
	assert.Zero(t, n)
	require.ErrorIs(t, store.DisableTOTP(ctx, missing), model.ErrNotFound)
}

func runIdentitySessions(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	user, other := newUser(t, store), newUser(t, store)
	firstSession, secondSession := newSession(t, user, 0), newSession(t, user, 10)
	firstSession.MFAAt = at(0)
	require.NoError(t, store.CreateSession(ctx, firstSession))
	require.NoError(t, store.CreateSession(ctx, secondSession))

	got, err := store.GetSessionByTokenHash(ctx, firstSession.TokenHash)
	require.NoError(t, err)
	assert.Equal(t, firstSession.ID, got.ID)
	assert.Equal(t, user.ID, got.UserID)
	assert.Equal(t, firstSession.TokenHash, got.TokenHash)
	assert.Equal(t, "192.0.2.7", got.IP)
	assert.Equal(t, "test-agent", got.UserAgent)
	sameTime(t, at(0), got.MFAAt)
	sameTime(t, at(0), got.LastSeenAt, "LastSeenAt starts at CreatedAt")
	sameTime(t, firstSession.IdleExpiresAt, got.IdleExpiresAt)
	sameTime(t, firstSession.AbsoluteExpiresAt, got.AbsoluteExpiresAt)
	_, err = store.GetSessionByTokenHash(ctx, hashOf("nope"))
	require.ErrorIs(t, err, model.ErrNotFound)

	dup := newSession(t, user, 1)
	dup.TokenHash = firstSession.TokenHash
	require.ErrorIs(t, store.CreateSession(ctx, dup), model.ErrConflict)
	bad := newSession(t, user, 1)
	bad.TokenHash = []byte{1, 2}
	require.ErrorIs(t, store.CreateSession(ctx, bad), model.ErrInvalid)
	bad = newSession(t, user, 1)
	bad.IdleExpiresAt = time.Time{}
	require.ErrorIs(t, store.CreateSession(ctx, bad), model.ErrInvalid)
	orphan := newSession(t, model.User{ID: model.NewUserID(newUUID(t))}, 1)
	require.ErrorIs(t, store.CreateSession(ctx, orphan), model.ErrNotFound)

	list, err := store.ListSessions(ctx, user.ID, at(20))
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, secondSession.ID, list[0].ID, "newest first")
	list, err = store.ListSessions(ctx, user.ID, at(3600))
	require.NoError(t, err)
	require.Len(t, list, 1, "s1 idle-expired at 3600")
	assert.Equal(t, secondSession.ID, list[0].ID)

	// Touch extends the idle expiry, never past the absolute one.
	require.NoError(t, store.TouchSession(ctx, firstSession.ID, at(100), at(100+3600)))
	got, err = store.GetSessionByTokenHash(ctx, firstSession.TokenHash)
	require.NoError(t, err)
	sameTime(t, at(100), got.LastSeenAt)
	sameTime(t, at(3700), got.IdleExpiresAt)
	require.NoError(t, store.TouchSession(ctx, firstSession.ID, at(200), at(99999)))
	got, err = store.GetSessionByTokenHash(ctx, firstSession.TokenHash)
	require.NoError(t, err)
	sameTime(t, firstSession.AbsoluteExpiresAt, got.IdleExpiresAt, "capped by the absolute expiry")
	require.ErrorIs(t, store.TouchSession(ctx, model.NewSessionID(newUUID(t)), at(1), at(2)), model.ErrNotFound)

	require.ErrorIs(t, store.RevokeSession(ctx, other.ID, firstSession.ID, at(300)), model.ErrNotFound, "another user's session")
	require.NoError(t, store.RevokeSession(ctx, user.ID, firstSession.ID, at(300)))
	require.NoError(t, store.RevokeSession(ctx, user.ID, firstSession.ID, at(400)))
	got, err = store.GetSessionByTokenHash(ctx, firstSession.TokenHash)
	require.NoError(t, err)
	sameTime(t, at(300), got.RevokedAt, "the first revocation time is kept")
	assert.False(t, got.Live(at(301)))
	require.ErrorIs(t, store.TouchSession(ctx, firstSession.ID, at(500), at(600)), model.ErrNotFound, "revoked sessions are not touched")

	os := newSession(t, other, 0)
	require.NoError(t, store.CreateSession(ctx, os))
	n, err := store.RevokeUserSessions(ctx, user.ID, at(500))
	require.NoError(t, err)
	assert.Equal(t, 1, n, "only s2 was still unrevoked")
	list, err = store.ListSessions(ctx, other.ID, at(20))
	require.NoError(t, err)
	assert.Len(t, list, 1, "other users keep their sessions")
}

func runIdentityTokens(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	user := newUser(t, store)
	tok := model.IdentityToken{Hash: hashOf(unique("tok")), UserID: user.ID, Purpose: model.TokenEmailVerify, CreatedAt: at(0), ExpiresAt: at(60)}
	require.NoError(t, store.CreateToken(ctx, tok))
	require.ErrorIs(t, store.CreateToken(ctx, tok), model.ErrConflict)
	bad := tok
	bad.Hash = hashOf(unique("x"))
	bad.Purpose = "other"
	require.ErrorIs(t, store.CreateToken(ctx, bad), model.ErrInvalid)
	bad.Purpose, bad.ExpiresAt = model.TokenEmailVerify, time.Time{}
	require.ErrorIs(t, store.CreateToken(ctx, bad), model.ErrInvalid)
	bad.ExpiresAt, bad.UserID = at(60), model.NewUserID(newUUID(t))
	require.ErrorIs(t, store.CreateToken(ctx, bad), model.ErrNotFound)

	_, err := store.GetToken(ctx, model.TokenPasswordReset, tok.Hash, at(1))
	require.ErrorIs(t, err, model.ErrNotFound, "another purpose")
	_, err = store.GetToken(ctx, model.TokenEmailVerify, tok.Hash, at(60))
	require.ErrorIs(t, err, model.ErrNotFound, "expired")
	got, err := store.GetToken(ctx, model.TokenEmailVerify, tok.Hash, at(1))
	require.NoError(t, err)
	assert.Equal(t, user.ID, got.UserID)
	assert.True(t, got.UsedAt.IsZero(), "GetToken does not consume")

	_, err = store.ConsumeToken(ctx, model.TokenMFALogin, tok.Hash, at(1))
	require.ErrorIs(t, err, model.ErrNotFound)
	errs := race(raceCount, func(int) error {
		return errOf(store.ConsumeToken(ctx, model.TokenEmailVerify, tok.Hash, at(2)))
	})
	exactlyOneWins(t, errs, model.ErrNotFound)
	_, err = store.GetToken(ctx, model.TokenEmailVerify, tok.Hash, at(3))
	require.ErrorIs(t, err, model.ErrNotFound, "used")

	late := model.IdentityToken{Hash: hashOf(unique("late")), UserID: user.ID, Purpose: model.TokenPasswordReset, CreatedAt: at(0), ExpiresAt: at(10)}
	require.NoError(t, store.CreateToken(ctx, late))
	_, err = store.ConsumeToken(ctx, model.TokenPasswordReset, late.Hash, at(10))
	require.ErrorIs(t, err, model.ErrNotFound, "expired tokens cannot be consumed")
}

// runIdentityCreateOrganization checks that an organization and its owner
// are created together or not at all.
func runIdentityCreateOrganization(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, tenants := newStore(t)
	owner := newUser(t, store)
	org := model.Organization{
		ID: model.NewOrgID(newUUID(t)), Slug: unique("org-"), Name: "Console Org",
		TrustTier: model.TrustProbation, CreatedAt: base,
	}
	member := model.Membership{OrgID: org.ID, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: base}
	require.NoError(t, store.CreateOrganization(ctx, org, member))
	got, err := tenants.Organizations.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, org.Slug, got.Slug)
	m, err := store.GetMembership(ctx, org.ID, owner.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RoleOwner, m.Role)
	assert.Equal(t, owner.Email, m.Email)

	// A taken slug, or an owner who does not exist, leaves nothing behind.
	again := org
	again.ID = model.NewOrgID(newUUID(t))
	require.ErrorIs(t, store.CreateOrganization(ctx, again, model.Membership{OrgID: again.ID, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: base}), model.ErrConflict)
	ghost := model.Organization{ID: model.NewOrgID(newUUID(t)), Slug: unique("org-"), Name: "Ghost", CreatedAt: base}
	err = store.CreateOrganization(ctx, ghost, model.Membership{OrgID: ghost.ID, UserID: model.NewUserID(newUUID(t)), Role: model.RoleOwner, CreatedAt: base})
	require.ErrorIs(t, err, model.ErrNotFound)
	for _, id := range []model.OrgID{again.ID, ghost.ID} {
		_, err = tenants.Organizations.GetOrganization(ctx, id)
		require.ErrorIs(t, err, model.ErrNotFound, "no organization without its owner")
	}
	// The ghost's slug is still free.
	ghost.ID = model.NewOrgID(newUUID(t))
	require.NoError(t, store.CreateOrganization(ctx, ghost, model.Membership{OrgID: ghost.ID, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: base}))

	other := model.Organization{ID: model.NewOrgID(newUUID(t)), Slug: unique("org-"), Name: "X", CreatedAt: base}
	for name, owner := range map[string]model.Membership{
		"another organization": {OrgID: missingOrg(t), UserID: owner.ID, Role: model.RoleOwner, CreatedAt: base},
		"unknown role":         {OrgID: other.ID, UserID: owner.ID, Role: "god", CreatedAt: base},
		"no time":              {OrgID: other.ID, UserID: owner.ID, Role: model.RoleOwner},
		"no user":              {OrgID: other.ID, Role: model.RoleOwner, CreatedAt: base},
	} {
		require.ErrorIs(t, store.CreateOrganization(ctx, other, owner), model.ErrInvalid, name)
	}
}

func runIdentityMembers(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, tenants := newStore(t)
	orgA, orgB := newOrg(t, tenants).ID, newOrg(t, tenants).ID
	owner, dev, outsider := newUser(t, store), newUser(t, store), newUser(t, store)
	require.NoError(t, store.AddMembership(ctx, model.Membership{OrgID: orgA, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: at(0)}))
	require.NoError(t, store.AddMembership(ctx, model.Membership{OrgID: orgA, UserID: dev.ID, Role: model.RoleDeveloper, CreatedAt: at(1)}))
	require.NoError(t, store.AddMembership(ctx, model.Membership{OrgID: orgB, UserID: outsider.ID, Role: model.RoleOwner, CreatedAt: at(2)}))
	require.ErrorIs(t, store.AddMembership(ctx, model.Membership{OrgID: orgA, UserID: dev.ID, Role: model.RoleAdmin, CreatedAt: at(3)}), model.ErrConflict)
	require.ErrorIs(t, store.AddMembership(ctx, model.Membership{OrgID: orgA, UserID: outsider.ID, Role: "god", CreatedAt: at(3)}), model.ErrInvalid)
	require.ErrorIs(t, store.AddMembership(ctx, model.Membership{OrgID: orgA, UserID: outsider.ID, Role: model.RoleAdmin}), model.ErrInvalid)
	require.ErrorIs(t, store.AddMembership(ctx, model.Membership{OrgID: missingOrg(t), UserID: outsider.ID, Role: model.RoleAdmin, CreatedAt: at(3)}), model.ErrNotFound)
	require.ErrorIs(t, store.AddMembership(ctx, model.Membership{OrgID: orgA, UserID: model.NewUserID(newUUID(t)), Role: model.RoleAdmin, CreatedAt: at(3)}), model.ErrNotFound)

	membership, err := store.GetMembership(ctx, orgA, dev.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RoleDeveloper, membership.Role)
	assert.Equal(t, dev.Email, membership.Email)
	sameTime(t, at(1), membership.CreatedAt)
	_, err = store.GetMembership(ctx, orgB, dev.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "no membership in another organization")

	mine, err := store.ListUserMemberships(ctx, owner.ID)
	require.NoError(t, err)
	require.Len(t, mine, 1)
	assert.Equal(t, orgA, mine[0].OrgID)

	members := collect(t, 1, func(p model.PageRequest) (model.Page[model.Membership], error) {
		return store.ListMembers(ctx, orgA, p)
	})
	require.Len(t, members, 2, "orgB's member is not listed")
	assert.Equal(t, owner.ID, members[0].UserID, "oldest first")
	assert.Equal(t, dev.ID, members[1].UserID)
	assert.Equal(t, dev.Email, members[1].Email)
	_, err = store.ListMembers(ctx, orgA, model.PageRequest{Cursor: "@@"})
	require.ErrorIs(t, err, model.ErrInvalid)

	// The last owner can be neither demoted nor removed.
	_, err = store.SetMemberRole(ctx, orgA, owner.ID, owner.ID, model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrConflict)
	require.ErrorIs(t, store.RemoveMember(ctx, orgA, owner.ID, owner.ID), model.ErrConflict)
	_, err = store.SetMemberRole(ctx, orgA, owner.ID, dev.ID, "god")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = store.SetMemberRole(ctx, orgB, outsider.ID, dev.ID, model.RoleAdmin)
	require.ErrorIs(t, err, model.ErrNotFound, "not a member of orgB")
	membership, err = store.SetMemberRole(ctx, orgA, owner.ID, dev.ID, model.RoleOwner)
	require.NoError(t, err)
	assert.Equal(t, model.RoleOwner, membership.Role)

	// Two owners demoting themselves at once: exactly one succeeds.
	errs := race(2, func(i int) error {
		self := []model.UserID{owner.ID, dev.ID}[i]
		return errOf(store.SetMemberRole(ctx, orgA, self, self, model.RoleAdmin))
	})
	exactlyOneWins(t, errs, model.ErrConflict)

	require.ErrorIs(t, store.RemoveMember(ctx, orgB, outsider.ID, dev.ID), model.ErrNotFound)
	admin, stillOwner := owner.ID, dev.ID
	if m, err := store.GetMembership(ctx, orgA, owner.ID); err == nil && m.Role == model.RoleOwner {
		admin, stillOwner = dev.ID, owner.ID
	}
	require.NoError(t, store.RemoveMember(ctx, orgA, stillOwner, admin))
	_, err = store.GetMembership(ctx, orgA, admin)
	require.ErrorIs(t, err, model.ErrNotFound)
}

// runIdentityMemberActors checks that SetMemberRole and RemoveMember judge
// the actor against the rows they lock, not a role read earlier.
func runIdentityMemberActors(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, tenants := newStore(t)
	org := newOrg(t, tenants).ID
	owner, admin, dev, mkt, outsider := newUser(t, store), newUser(t, store), newUser(t, store), newUser(t, store), newUser(t, store)
	for i, m := range []model.Membership{
		{UserID: owner.ID, Role: model.RoleOwner},
		{UserID: admin.ID, Role: model.RoleAdmin},
		{UserID: dev.ID, Role: model.RoleDeveloper},
		{UserID: mkt.ID, Role: model.RoleMarketer},
	} {
		m.OrgID, m.CreatedAt = org, at(i)
		require.NoError(t, store.AddMembership(ctx, m))
	}
	denied := func(err error, what string) {
		t.Helper()
		require.ErrorIs(t, err, model.ErrPermissionDenied, what)
	}

	// An owner promotes dev; the admin's change, decided on the old role,
	// is refused by the store.
	_, err := store.SetMemberRole(ctx, org, owner.ID, dev.ID, model.RoleOwner)
	require.NoError(t, err)
	denied(errOf(store.SetMemberRole(ctx, org, admin.ID, dev.ID, model.RoleMarketer)), "an admin cannot demote an owner")
	denied(store.RemoveMember(ctx, org, admin.ID, dev.ID), "an admin cannot remove an owner")
	denied(errOf(store.SetMemberRole(ctx, org, admin.ID, mkt.ID, model.RoleOwner)), "an admin cannot make owners")
	denied(errOf(store.SetMemberRole(ctx, org, outsider.ID, mkt.ID, model.RoleDeveloper)), "a non-member")
	denied(store.RemoveMember(ctx, org, outsider.ID, mkt.ID), "a non-member")
	denied(errOf(store.SetMemberRole(ctx, org, model.UserID("usr_bad"), mkt.ID, model.RoleDeveloper)), "a malformed actor")
	denied(store.RemoveMember(ctx, org, model.UserID("usr_bad"), mkt.ID), "a malformed actor")

	// The admin is demoted; what it may do is judged on the new role.
	_, err = store.SetMemberRole(ctx, org, owner.ID, admin.ID, model.RoleDeveloper)
	require.NoError(t, err)
	denied(errOf(store.SetMemberRole(ctx, org, admin.ID, mkt.ID, model.RoleDeveloper)), "a developer has no member:write")
	denied(store.RemoveMember(ctx, org, admin.ID, mkt.ID), "a developer has no member:write")

	// Any member may leave; an owner may change anyone.
	require.NoError(t, store.RemoveMember(ctx, org, mkt.ID, mkt.ID))
	m, err := store.SetMemberRole(ctx, org, owner.ID, admin.ID, model.RoleAdmin)
	require.NoError(t, err)
	assert.Equal(t, model.RoleAdmin, m.Role)
}

func runIdentityInvitations(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, tenants := newStore(t)
	orgA, orgB := newOrg(t, tenants).ID, newOrg(t, tenants).ID
	owner, invitee := newUser(t, store), newUser(t, store)

	inv := newInvitation(t, orgA, owner.ID, invitee.Email, 0)
	require.NoError(t, store.CreateInvitation(ctx, inv))
	require.ErrorIs(t, store.CreateInvitation(ctx, inv), model.ErrConflict)
	bad := newInvitation(t, orgA, owner.ID, invitee.Email, 0)
	bad.Role = "god"
	require.ErrorIs(t, store.CreateInvitation(ctx, bad), model.ErrInvalid)
	bad = newInvitation(t, missingOrg(t), owner.ID, invitee.Email, 0)
	require.ErrorIs(t, store.CreateInvitation(ctx, bad), model.ErrNotFound)
	bad = newInvitation(t, orgA, model.NewUserID(newUUID(t)), invitee.Email, 0)
	require.ErrorIs(t, store.CreateInvitation(ctx, bad), model.ErrNotFound)

	revoked := newInvitation(t, orgA, owner.ID, "someone@example.org", 1)
	require.NoError(t, store.CreateInvitation(ctx, revoked))
	list, err := store.ListInvitations(ctx, orgA, at(5))
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, revoked.ID, list[0].ID, "newest first")
	list, err = store.ListInvitations(ctx, orgB, at(5))
	require.NoError(t, err)
	assert.Empty(t, list)

	require.ErrorIs(t, store.RevokeInvitation(ctx, orgB, revoked.ID, at(6)), model.ErrNotFound, "another organization's invitation")
	require.NoError(t, store.RevokeInvitation(ctx, orgA, revoked.ID, at(6)))
	require.ErrorIs(t, store.RevokeInvitation(ctx, orgA, revoked.ID, at(7)), model.ErrNotFound, "no longer pending")
	_, err = store.AcceptInvitation(ctx, revoked.TokenHash, invitee.ID, "someone@example.org", at(8))
	require.ErrorIs(t, err, model.ErrNotFound, "revoked")

	_, err = store.AcceptInvitation(ctx, inv.TokenHash, owner.ID, owner.Email, at(8))
	require.ErrorIs(t, err, model.ErrNotFound, "addressed to someone else")
	_, err = store.AcceptInvitation(ctx, inv.TokenHash, invitee.ID, invitee.Email, at(3600))
	require.ErrorIs(t, err, model.ErrNotFound, "expired")

	errs := race(raceCount, func(int) error {
		return errOf(store.AcceptInvitation(ctx, inv.TokenHash, invitee.ID, invitee.Email, at(9)))
	})
	wins := 0
	for _, err := range errs {
		if err == nil {
			wins++
		}
	}
	assert.Equal(t, 1, wins, "exactly one accept wins")
	m, err := store.GetMembership(ctx, orgA, invitee.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RoleDeveloper, m.Role)
	list, err = store.ListInvitations(ctx, orgA, at(10))
	require.NoError(t, err)
	assert.Empty(t, list, "accepted invitations are not pending")

	// Already a member: refused and the invitation stays pending.
	again := newInvitation(t, orgA, owner.ID, invitee.Email, 20)
	require.NoError(t, store.CreateInvitation(ctx, again))
	_, err = store.AcceptInvitation(ctx, again.TokenHash, invitee.ID, invitee.Email, at(21))
	require.ErrorIs(t, err, model.ErrConflict)
	list, err = store.ListInvitations(ctx, orgA, at(22))
	require.NoError(t, err)
	assert.Len(t, list, 1)
}

func runIdentityEvents(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, tenants := newStore(t)
	user := newUser(t, store)
	org := newOrg(t, tenants).ID
	ids := make([]model.UUID, 0, 3)
	for i := range 3 {
		e := model.IdentityEvent{ID: newUUID(t), UserID: user.ID, OrgID: org, Action: "identity.login", Result: "OK", IP: "2001:db8::1", RequestID: "req_1", OccurredAt: at(i)}
		require.NoError(t, store.AppendIdentityEvent(ctx, e))
		ids = append(ids, e.ID)
	}
	anon := model.IdentityEvent{ID: newUUID(t), Action: "identity.login", Result: "UNAUTHENTICATED", OccurredAt: at(9)}
	require.NoError(t, store.AppendIdentityEvent(ctx, anon))
	require.ErrorIs(t, store.AppendIdentityEvent(ctx, anon), model.ErrConflict)
	require.ErrorIs(t, store.AppendIdentityEvent(ctx, model.IdentityEvent{ID: newUUID(t), OccurredAt: at(1)}), model.ErrInvalid)
	require.ErrorIs(t, store.AppendIdentityEvent(ctx, model.IdentityEvent{ID: newUUID(t), Action: "x"}), model.ErrInvalid)

	got := collect(t, 2, func(p model.PageRequest) (model.Page[model.IdentityEvent], error) {
		return store.ListIdentityEvents(ctx, user.ID, p)
	})
	require.Len(t, got, 3)
	assert.Equal(t, ids[2], got[0].ID, "newest first")
	assert.Equal(t, "2001:db8::1", got[0].IP)
	assert.Equal(t, org, got[0].OrgID)
	assert.Equal(t, "req_1", got[0].RequestID)
	assert.Equal(t, "OK", got[0].Result)
}
