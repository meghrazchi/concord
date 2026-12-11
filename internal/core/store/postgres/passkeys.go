//nolint:wrapcheck // storedb errors are returned to IdentityStore.run, which translates them with mapErr.
package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func passkeyUUID(id model.PasskeyID) (uuid.UUID, error) { return fromModel(id.UUID()) }

func parsePasskey(id model.PasskeyID) (model.UUID, error) { return id.UUID() }

func toPasskey(r *storedb.WebauthnCredential) model.Passkey {
	return model.Passkey{
		ID: model.NewPasskeyID(model.UUID(r.ID)), UserID: toUserID(r.UserID), CredentialID: r.CredentialID,
		PublicKey: r.PublicKey, Name: r.Name, AttestationType: r.AttestationType, AAGUID: r.Aaguid,
		Transports: r.Transports, SignCount: uint32(r.SignCount), //nolint:gosec // G115: the column holds a uint32 (CHECK sign_count >= 0, written from one).
		BackupEligible: r.BackupEligible, BackupState: r.BackupState, CreatedAt: utc(r.CreatedAt),
		LastUsedAt: optionalTime(r.LastUsedAt), CloneSuspectedAt: optionalTime(r.CloneSuspectedAt),
	}
}

// CreatePasskey implements ports.IdentityStore.
func (s *IdentityStore) CreatePasskey(ctx context.Context, passkey model.Passkey, recoveryCodeHashes [][]byte) error {
	if err := passkey.Validate(); err != nil {
		return err
	}
	for _, h := range recoveryCodeHashes {
		if !validHash(h) {
			return model.Invalid("recovery_codes", "every hash must be 32 bytes")
		}
	}
	id, err := passkeyUUID(passkey.ID)
	if err != nil {
		return err
	}
	userID, err := userUUID(passkey.UserID)
	if err != nil {
		return err
	}
	transports := passkey.Transports
	if transports == nil {
		transports = []string{}
	}
	aaguid := passkey.AAGUID
	if aaguid == nil {
		aaguid = []byte{}
	}
	return s.run(ctx, "create passkey", func(queries *storedb.Queries) error {
		// Locking the user's row serializes concurrent registrations, so the
		// count below cannot be passed by two racing calls.
		if _, err := queries.LockUser(ctx, userID); err != nil {
			return err
		}
		owned, err := queries.CountPasskeys(ctx, userID)
		if err != nil {
			return err
		}
		if owned >= model.MaxPasskeysPerUser {
			return conflict("passkey limit")
		}
		if err := queries.CreatePasskey(ctx, storedb.CreatePasskeyParams{
			ID: id, UserID: userID, CredentialID: passkey.CredentialID, PublicKey: passkey.PublicKey, Name: passkey.Name,
			AttestationType: passkey.AttestationType, Aaguid: aaguid, Transports: transports,
			SignCount: int64(passkey.SignCount), BackupEligible: passkey.BackupEligible, BackupState: passkey.BackupState,
			CreatedAt: passkey.CreatedAt,
		}); err != nil {
			return err
		}
		if err := one(queries.SetPasskeyEnabled(ctx, storedb.SetPasskeyEnabledParams{ID: userID, Enabled: true})); err != nil {
			return err
		}
		if len(recoveryCodeHashes) == 0 {
			return nil
		}
		return replaceRecoveryCodes(ctx, queries, userID, recoveryCodeHashes, passkey.CreatedAt)
	})
}

// GetPasskeyByCredentialID implements ports.IdentityStore.
func (s *IdentityStore) GetPasskeyByCredentialID(ctx context.Context, credentialID []byte) (model.Passkey, error) {
	var row storedb.WebauthnCredential
	err := s.run(ctx, "get passkey", func(queries *storedb.Queries) error {
		var err error
		row, err = queries.GetPasskeyByCredentialID(ctx, credentialID)
		return err
	})
	if err != nil {
		return model.Passkey{}, err
	}
	return toPasskey(&row), nil
}

// ListPasskeys implements ports.IdentityStore.
func (s *IdentityStore) ListPasskeys(ctx context.Context, userID model.UserID) ([]model.Passkey, error) {
	u, ok := maybeUUID(userID, parseUser, "user")
	if !ok {
		return []model.Passkey{}, nil
	}
	var rows []storedb.WebauthnCredential
	err := s.run(ctx, "list passkeys", func(queries *storedb.Queries) error {
		var err error
		rows, err = queries.ListPasskeys(ctx, storedb.ListPasskeysParams{UserID: u, MaxRows: model.MaxPasskeysPerUser})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.Passkey, 0, len(rows))
	for i := range rows {
		out = append(out, toPasskey(&rows[i]))
	}
	return out, nil
}

// DeletePasskey implements ports.IdentityStore.
func (s *IdentityStore) DeletePasskey(ctx context.Context, userID model.UserID, id model.PasskeyID) error {
	owner, err := lookupUUID(userID, parseUser, "passkey")
	if err != nil {
		return err
	}
	passkeyID, err := lookupUUID(id, parsePasskey, "passkey")
	if err != nil {
		return err
	}
	return s.run(ctx, "delete passkey", func(queries *storedb.Queries) error {
		if _, err := queries.LockUser(ctx, owner); err != nil {
			return err
		}
		if err := one(queries.DeletePasskey(ctx, storedb.DeletePasskeyParams{ID: passkeyID, UserID: owner})); err != nil {
			return err
		}
		remaining, err := queries.CountPasskeys(ctx, owner)
		if err != nil {
			return err
		}
		return one(queries.SetPasskeyEnabled(ctx, storedb.SetPasskeyEnabledParams{ID: owner, Enabled: remaining > 0}))
	})
}

// RecordPasskeyUse implements ports.IdentityStore.
func (s *IdentityStore) RecordPasskeyUse(ctx context.Context, id model.PasskeyID, signCount uint32, backupState bool, at time.Time) error {
	p, err := lookupUUID(id, parsePasskey, "passkey")
	if err != nil {
		return err
	}
	return s.run(ctx, "record passkey use", func(queries *storedb.Queries) error {
		n, err := queries.RecordPasskeyUse(ctx, storedb.RecordPasskeyUseParams{ID: p, SignCount: int64(signCount), BackupState: backupState, At: &at})
		if err != nil || n > 0 {
			return err
		}
		exists, err := queries.PasskeyExists(ctx, p)
		if err != nil {
			return err
		}
		if !exists {
			return notFound("passkey")
		}
		return conflict("passkey sign counter")
	})
}

// FlagPasskeyClone implements ports.IdentityStore.
func (s *IdentityStore) FlagPasskeyClone(ctx context.Context, id model.PasskeyID, at time.Time) error {
	p, err := lookupUUID(id, parsePasskey, "passkey")
	if err != nil {
		return err
	}
	return s.run(ctx, "flag passkey clone", func(queries *storedb.Queries) error {
		return one(queries.FlagPasskeyClone(ctx, storedb.FlagPasskeyCloneParams{ID: p, At: &at}))
	})
}

// CreatePasskeyChallenge implements ports.IdentityStore.
func (s *IdentityStore) CreatePasskeyChallenge(ctx context.Context, challenge model.PasskeyChallenge) error {
	if err := challenge.Validate(); err != nil {
		return err
	}
	var userID *uuid.UUID
	if challenge.UserID != "" {
		u, err := userUUID(challenge.UserID)
		if err != nil {
			return err
		}
		userID = &u
	}
	return s.run(ctx, "create passkey challenge", func(queries *storedb.Queries) error {
		if err := queries.DeleteExpiredPasskeyChallenges(ctx, challenge.CreatedAt); err != nil {
			return err
		}
		return queries.CreatePasskeyChallenge(ctx, storedb.CreatePasskeyChallengeParams{
			TokenHash: challenge.TokenHash, UserID: userID, Purpose: string(challenge.Purpose),
			SessionData: challenge.SessionData, CreatedAt: challenge.CreatedAt, ExpiresAt: challenge.ExpiresAt,
		})
	})
}

// ConsumePasskeyChallenge implements ports.IdentityStore.
func (s *IdentityStore) ConsumePasskeyChallenge(ctx context.Context, purpose model.PasskeyPurpose, hash []byte, now time.Time) (model.PasskeyChallenge, error) {
	if !validHash(hash) {
		return model.PasskeyChallenge{}, notFound("passkey challenge")
	}
	var row storedb.WebauthnChallenge
	err := s.run(ctx, "consume passkey challenge", func(queries *storedb.Queries) error {
		var err error
		row, err = queries.ConsumePasskeyChallenge(ctx, storedb.ConsumePasskeyChallengeParams{TokenHash: hash, Purpose: string(purpose), Now: now})
		return err
	})
	if err != nil {
		return model.PasskeyChallenge{}, err
	}
	return model.PasskeyChallenge{
		TokenHash: row.TokenHash, UserID: optionalUserID(row.UserID), Purpose: model.PasskeyPurpose(row.Purpose),
		SessionData: row.SessionData, CreatedAt: utc(row.CreatedAt), ExpiresAt: utc(row.ExpiresAt),
	}, nil
}
