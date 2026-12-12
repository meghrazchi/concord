package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func newPasskey(t *testing.T, owner model.UserID, n int) model.Passkey {
	t.Helper()
	return model.Passkey{
		ID: model.NewPasskeyID(newUUID(t)), UserID: owner, CredentialID: hashOf(unique("cred")),
		PublicKey: []byte(unique("pub")), Name: "Laptop", AttestationType: "none",
		AAGUID: make([]byte, 16), Transports: []string{"internal", "hybrid"}, BackupEligible: true,
		CreatedAt: at(n),
	}
}

func newChallenge(user model.UserID, purpose model.PasskeyPurpose, expires int) model.PasskeyChallenge {
	return model.PasskeyChallenge{
		TokenHash: hashOf(unique("challenge")), UserID: user, Purpose: purpose,
		SessionData: []byte(`{"challenge":"abc"}`), CreatedAt: at(0), ExpiresAt: at(expires),
	}
}

// runIdentityPasskeys checks the passkey credentials of ports.IdentityStore.
func runIdentityPasskeys(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	owner, other, solo, full := newUser(t, store), newUser(t, store), newUser(t, store), newUser(t, store)
	recovering := newUser(t, store)

	first := newPasskey(t, owner.ID, 1)
	require.NoError(t, store.CreatePasskey(ctx, first, nil))
	got, err := store.GetUser(ctx, owner.ID)
	require.NoError(t, err)
	assert.True(t, got.PasskeyEnabled, "the first passkey turns the flag on")
	assert.True(t, got.MFAEnabled())

	t.Run("rejects invalid and duplicate passkeys", func(t *testing.T) {
		require.ErrorIs(t, store.CreatePasskey(ctx, first, nil), model.ErrConflict, "same ID")
		sameCredential := newPasskey(t, other.ID, 2)
		sameCredential.CredentialID = first.CredentialID
		require.ErrorIs(t, store.CreatePasskey(ctx, sameCredential, nil), model.ErrConflict, "a credential ID belongs to one user")
		for name, mutate := range map[string]func(*model.Passkey){
			"no public key": func(p *model.Passkey) { p.PublicKey = nil },
			"no name":       func(p *model.Passkey) { p.Name = "" },
			"long name":     func(p *model.Passkey) { p.Name = string(make([]byte, model.MaxPasskeyNameLen+1)) },
			"odd aaguid":    func(p *model.Passkey) { p.AAGUID = []byte{1} },
			"no time":       func(p *model.Passkey) { p.CreatedAt = time.Time{} },
		} {
			bad := newPasskey(t, owner.ID, 3)
			mutate(&bad)
			require.ErrorIs(t, store.CreatePasskey(ctx, bad, nil), model.ErrInvalid, name)
		}
		unknownUser := newPasskey(t, model.NewUserID(newUUID(t)), 3)
		require.ErrorIs(t, store.CreatePasskey(ctx, unknownUser, nil), model.ErrNotFound)
	})

	t.Run("stores and lists in registration order", func(t *testing.T) {
		second := newPasskey(t, owner.ID, 5)
		require.NoError(t, store.CreatePasskey(ctx, second, nil))
		require.NoError(t, store.CreatePasskey(ctx, newPasskey(t, other.ID, 4), nil))
		list, err := store.ListPasskeys(ctx, owner.ID)
		require.NoError(t, err)
		require.Len(t, list, 2)
		assert.Equal(t, []model.PasskeyID{first.ID, second.ID}, []model.PasskeyID{list[0].ID, list[1].ID})
		assert.Equal(t, first.CredentialID, list[0].CredentialID)
		assert.Equal(t, first.Transports, list[0].Transports)
		assert.True(t, list[0].BackupEligible)
		byCredential, err := store.GetPasskeyByCredentialID(ctx, first.CredentialID)
		require.NoError(t, err)
		assert.Equal(t, owner.ID, byCredential.UserID)
		_, err = store.GetPasskeyByCredentialID(ctx, []byte("unknown"))
		require.ErrorIs(t, err, model.ErrNotFound)
		none, err := store.ListPasskeys(ctx, model.NewUserID(newUUID(t)))
		require.NoError(t, err)
		assert.Empty(t, none)
	})

	t.Run("first passkey can replace the recovery codes", func(t *testing.T) {
		codes := [][]byte{hashOf("rc-1"), hashOf("rc-2")}
		require.ErrorIs(t, store.CreatePasskey(ctx, newPasskey(t, recovering.ID, 40), [][]byte{{1}}), model.ErrInvalid, "a short hash")
		require.NoError(t, store.CreatePasskey(ctx, newPasskey(t, recovering.ID, 41), codes))
		left, err := store.CountRecoveryCodes(ctx, recovering.ID)
		require.NoError(t, err)
		assert.Equal(t, 2, left)
		require.NoError(t, store.UseRecoveryCode(ctx, recovering.ID, codes[0], at(1)))

		require.NoError(t, store.CreatePasskey(ctx, newPasskey(t, recovering.ID, 42), nil))
		left, err = store.CountRecoveryCodes(ctx, recovering.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, left, "no hashes leave the codes as they are")

		require.NoError(t, store.PutPendingTOTP(ctx, recovering.ID, []byte("sealed")))
		require.NoError(t, store.EnableTOTP(ctx, recovering.ID, 1, at(2), [][]byte{hashOf("rc-3")}))
		require.NoError(t, store.DisableTOTP(ctx, recovering.ID))
		left, err = store.CountRecoveryCodes(ctx, recovering.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, left, "turning TOTP off keeps the codes that guard a passkey")
	})

	t.Run("sign counter only moves forward", func(t *testing.T) {
		counted := newPasskey(t, owner.ID, 6)
		require.NoError(t, store.CreatePasskey(ctx, counted, nil))
		require.NoError(t, store.RecordPasskeyUse(ctx, counted.ID, 5, true, at(10)))
		require.ErrorIs(t, store.RecordPasskeyUse(ctx, counted.ID, 5, true, at(11)), model.ErrConflict, "replay")
		require.ErrorIs(t, store.RecordPasskeyUse(ctx, counted.ID, 3, true, at(12)), model.ErrConflict, "regression")
		require.NoError(t, store.RecordPasskeyUse(ctx, counted.ID, 6, false, at(13)))
		saved, err := store.GetPasskeyByCredentialID(ctx, counted.CredentialID)
		require.NoError(t, err)
		assert.Equal(t, uint32(6), saved.SignCount)
		assert.False(t, saved.BackupState)
		assert.True(t, saved.LastUsedAt.Equal(at(13)))
		require.ErrorIs(t, store.RecordPasskeyUse(ctx, model.NewPasskeyID(newUUID(t)), 1, false, at(14)), model.ErrNotFound)

		errs := race(raceCount, func(int) error { return store.RecordPasskeyUse(ctx, counted.ID, 9, false, at(15)) })
		exactlyOneWins(t, errs, model.ErrConflict)
	})

	t.Run("authenticators without a counter keep working", func(t *testing.T) {
		uncounted := newPasskey(t, owner.ID, 7)
		require.NoError(t, store.CreatePasskey(ctx, uncounted, nil))
		require.NoError(t, store.RecordPasskeyUse(ctx, uncounted.ID, 0, true, at(20)))
		require.NoError(t, store.RecordPasskeyUse(ctx, uncounted.ID, 0, true, at(21)))
	})

	t.Run("flags a suspected clone once", func(t *testing.T) {
		suspect := newPasskey(t, owner.ID, 8)
		require.NoError(t, store.CreatePasskey(ctx, suspect, nil))
		require.NoError(t, store.FlagPasskeyClone(ctx, suspect.ID, at(30)))
		require.NoError(t, store.FlagPasskeyClone(ctx, suspect.ID, at(31)))
		saved, err := store.GetPasskeyByCredentialID(ctx, suspect.CredentialID)
		require.NoError(t, err)
		assert.True(t, saved.CloneSuspectedAt.Equal(at(30)), "the first time is kept")
		assert.False(t, saved.Usable())
		require.ErrorIs(t, store.FlagPasskeyClone(ctx, model.NewPasskeyID(newUUID(t)), at(32)), model.ErrNotFound)
	})

	t.Run("deletes only the owner's passkey", func(t *testing.T) {
		victim := newPasskey(t, other.ID, 9)
		require.NoError(t, store.CreatePasskey(ctx, victim, nil))
		require.ErrorIs(t, store.DeletePasskey(ctx, owner.ID, victim.ID), model.ErrNotFound, "another user's passkey")
		_, err := store.GetPasskeyByCredentialID(ctx, victim.CredentialID)
		require.NoError(t, err, "the other user's passkey survives")
	})

	t.Run("the flag follows the last passkey", func(t *testing.T) {
		older, newer := newPasskey(t, solo.ID, 1), newPasskey(t, solo.ID, 2)
		require.NoError(t, store.CreatePasskey(ctx, older, nil))
		require.NoError(t, store.CreatePasskey(ctx, newer, nil))
		require.NoError(t, store.DeletePasskey(ctx, solo.ID, older.ID))
		u, err := store.GetUser(ctx, solo.ID)
		require.NoError(t, err)
		assert.True(t, u.PasskeyEnabled)
		require.NoError(t, store.DeletePasskey(ctx, solo.ID, newer.ID))
		u, err = store.GetUser(ctx, solo.ID)
		require.NoError(t, err)
		assert.False(t, u.PasskeyEnabled)
		assert.False(t, u.MFAEnabled())
		require.ErrorIs(t, store.DeletePasskey(ctx, solo.ID, newer.ID), model.ErrNotFound)
	})

	t.Run("limits the passkeys of a user", func(t *testing.T) {
		for i := range model.MaxPasskeysPerUser {
			require.NoError(t, store.CreatePasskey(ctx, newPasskey(t, full.ID, i), nil))
		}
		require.ErrorIs(t, store.CreatePasskey(ctx, newPasskey(t, full.ID, 99), nil), model.ErrConflict)
		list, err := store.ListPasskeys(ctx, full.ID)
		require.NoError(t, err)
		assert.Len(t, list, model.MaxPasskeysPerUser)
	})
}

// runIdentityPasskeyChallenges checks the single-use ceremony challenges of
// ports.IdentityStore.
func runIdentityPasskeyChallenges(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	user := newUser(t, store)

	challenge := newChallenge(user.ID, model.PasskeyRegister, 60)
	require.NoError(t, store.CreatePasskeyChallenge(ctx, challenge))
	require.ErrorIs(t, store.CreatePasskeyChallenge(ctx, challenge), model.ErrConflict)
	for name, mutate := range map[string]func(*model.PasskeyChallenge){
		"unknown purpose": func(c *model.PasskeyChallenge) { c.Purpose = "other" },
		"short hash":      func(c *model.PasskeyChallenge) { c.TokenHash = []byte("short") },
		"no data":         func(c *model.PasskeyChallenge) { c.SessionData = nil },
		"no expiry":       func(c *model.PasskeyChallenge) { c.ExpiresAt = time.Time{} },
	} {
		bad := newChallenge(user.ID, model.PasskeyRegister, 60)
		mutate(&bad)
		require.ErrorIs(t, store.CreatePasskeyChallenge(ctx, bad), model.ErrInvalid, name)
	}
	require.ErrorIs(t, store.CreatePasskeyChallenge(ctx, newChallenge(model.NewUserID(newUUID(t)), model.PasskeyLogin, 60)), model.ErrNotFound)

	t.Run("another purpose does not consume it", func(t *testing.T) {
		_, err := store.ConsumePasskeyChallenge(ctx, model.PasskeyLogin, challenge.TokenHash, at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("answers once", func(t *testing.T) {
		errs := race(raceCount, func(int) error {
			return errOf(store.ConsumePasskeyChallenge(ctx, model.PasskeyRegister, challenge.TokenHash, at(2)))
		})
		exactlyOneWins(t, errs, model.ErrNotFound)
		_, err := store.ConsumePasskeyChallenge(ctx, model.PasskeyRegister, challenge.TokenHash, at(3))
		require.ErrorIs(t, err, model.ErrNotFound, "used")
	})

	t.Run("returns what was stored", func(t *testing.T) {
		usernameless := newChallenge("", model.PasskeyLogin, 60)
		require.NoError(t, store.CreatePasskeyChallenge(ctx, usernameless))
		got, err := store.ConsumePasskeyChallenge(ctx, model.PasskeyLogin, usernameless.TokenHash, at(1))
		require.NoError(t, err)
		assert.Empty(t, got.UserID)
		assert.Equal(t, usernameless.SessionData, got.SessionData)
		assert.Equal(t, model.PasskeyLogin, got.Purpose)
	})

	t.Run("expires", func(t *testing.T) {
		short := newChallenge(user.ID, model.PasskeyMFA, 10)
		require.NoError(t, store.CreatePasskeyChallenge(ctx, short))
		_, err := store.ConsumePasskeyChallenge(ctx, model.PasskeyMFA, short.TokenHash, at(10))
		require.ErrorIs(t, err, model.ErrNotFound, "at the expiry instant")
	})

	t.Run("an unknown hash is not found", func(t *testing.T) {
		_, err := store.ConsumePasskeyChallenge(ctx, model.PasskeyMFA, hashOf("never stored"), at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = store.ConsumePasskeyChallenge(ctx, model.PasskeyMFA, []byte("short"), at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
	})
}
