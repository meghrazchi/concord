package memory

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// CreatePasskey implements ports.IdentityStore.
func (s *Identity) CreatePasskey(ctx context.Context, passkey model.Passkey, recoveryCodeHashes [][]byte) error {
	if err := passkey.Validate(); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	for _, h := range recoveryCodeHashes {
		if !validHash(h) {
			return model.Invalid("recovery_codes", "every hash must be 32 bytes")
		}
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	user, ok := s.users[passkey.UserID]
	if !ok {
		return notFound("user")
	}
	owned := 0
	for key := range s.passkeys {
		existing := s.passkeys[key]
		if existing.ID == passkey.ID || bytes.Equal(existing.CredentialID, passkey.CredentialID) {
			return conflict("passkey")
		}
		if existing.UserID == passkey.UserID {
			owned++
		}
	}
	if owned >= model.MaxPasskeysPerUser {
		return conflict("passkey limit")
	}
	s.passkeys[passkey.ID] = passkey.Clone()
	user.PasskeyEnabled = true
	s.users[passkey.UserID] = user
	if len(recoveryCodeHashes) > 0 {
		s.codes[passkey.UserID] = newRecoveryCodes(recoveryCodeHashes)
	}
	return nil
}

// GetPasskeyByCredentialID implements ports.IdentityStore.
func (s *Identity) GetPasskeyByCredentialID(ctx context.Context, credentialID []byte) (model.Passkey, error) {
	if err := s.lock(ctx); err != nil {
		return model.Passkey{}, err
	}
	defer s.mu.Unlock()
	for key := range s.passkeys {
		if p := s.passkeys[key]; bytes.Equal(p.CredentialID, credentialID) {
			return p.Clone(), nil
		}
	}
	return model.Passkey{}, notFound("passkey")
}

// ListPasskeys implements ports.IdentityStore.
func (s *Identity) ListPasskeys(ctx context.Context, userID model.UserID) ([]model.Passkey, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	out := []model.Passkey{}
	for key := range s.passkeys {
		if p := s.passkeys[key]; p.UserID == userID {
			out = append(out, p.Clone())
		}
	}
	slices.SortFunc(out, func(a, b model.Passkey) int {
		return compareKeys(sortKey{a.CreatedAt, string(a.ID)}, sortKey{b.CreatedAt, string(b.ID)})
	})
	return out[:min(len(out), model.MaxPasskeysPerUser)], nil
}

// DeletePasskey implements ports.IdentityStore.
func (s *Identity) DeletePasskey(ctx context.Context, userID model.UserID, id model.PasskeyID) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if p, ok := s.passkeys[id]; !ok || p.UserID != userID {
		return notFound("passkey")
	}
	delete(s.passkeys, id)
	user := s.users[userID]
	user.PasskeyEnabled = false
	for key := range s.passkeys {
		if s.passkeys[key].UserID == userID {
			user.PasskeyEnabled = true
			break
		}
	}
	s.users[userID] = user
	return nil
}

// RecordPasskeyUse implements ports.IdentityStore.
func (s *Identity) RecordPasskeyUse(ctx context.Context, id model.PasskeyID, signCount uint32, backupState bool, usedAt time.Time) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	p, ok := s.passkeys[id]
	if !ok {
		return notFound("passkey")
	}
	if signCount <= p.SignCount && (signCount != 0 || p.SignCount != 0) {
		return conflict("passkey sign counter")
	}
	p.SignCount, p.BackupState, p.LastUsedAt = signCount, backupState, usedAt
	s.passkeys[id] = p
	return nil
}

// FlagPasskeyClone implements ports.IdentityStore.
func (s *Identity) FlagPasskeyClone(ctx context.Context, id model.PasskeyID, flaggedAt time.Time) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	p, ok := s.passkeys[id]
	if !ok {
		return notFound("passkey")
	}
	if p.CloneSuspectedAt.IsZero() {
		p.CloneSuspectedAt = flaggedAt
		s.passkeys[id] = p
	}
	return nil
}

// CreatePasskeyChallenge implements ports.IdentityStore.
func (s *Identity) CreatePasskeyChallenge(ctx context.Context, challenge model.PasskeyChallenge) error {
	if err := challenge.Validate(); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if challenge.UserID != "" {
		if _, ok := s.users[challenge.UserID]; !ok {
			return notFound("user")
		}
	}
	if _, ok := s.challenges[string(challenge.TokenHash)]; ok {
		return conflict("passkey challenge")
	}
	for key := range s.challenges {
		if s.challenges[key].ExpiresAt.Before(challenge.CreatedAt) {
			delete(s.challenges, key)
		}
	}
	challenge.TokenHash = bytes.Clone(challenge.TokenHash)
	challenge.SessionData = bytes.Clone(challenge.SessionData)
	s.challenges[string(challenge.TokenHash)] = challenge
	return nil
}

// ConsumePasskeyChallenge implements ports.IdentityStore.
func (s *Identity) ConsumePasskeyChallenge(ctx context.Context, purpose model.PasskeyPurpose, hash []byte, now time.Time) (model.PasskeyChallenge, error) {
	if err := s.lock(ctx); err != nil {
		return model.PasskeyChallenge{}, err
	}
	defer s.mu.Unlock()
	challenge, ok := s.challenges[string(hash)]
	if !ok || challenge.Purpose != purpose || !now.Before(challenge.ExpiresAt) {
		return model.PasskeyChallenge{}, notFound("passkey challenge")
	}
	delete(s.challenges, string(hash))
	return challenge, nil
}
