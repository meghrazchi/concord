package ports

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// MaxUserSessions bounds ListSessions (the oldest live sessions beyond it
// are not listed; they still expire on their own).
const MaxUserSessions = 100

// MaxUserMemberships bounds ListUserMemberships.
const MaxUserMemberships = 100

// MaxPendingInvitations bounds ListInvitations.
const MaxPendingInvitations = 100

// IdentityStore persists console identity (PLAN.md §3 blocks 2 and 15):
// users, sessions, single-use tokens, recovery codes, organization
// memberships and invitations, and the identity audit trail. Users and
// sessions are platform rows; the PostgreSQL driver reaches them as
// concord_identity, never as concord_app. The contract suite is
// porttest.RunIdentityStoreSuite.
//
// Token, session and code values are never passed to the store: only their
// SHA-256 (model.TokenHashLen bytes). Methods that must be atomic say so.
// Errors follow the package rules (ErrNotFound, ErrConflict, ErrInvalid).
type IdentityStore interface {
	// CreateUser stores u. Errors: ErrConflict when the ID or the e-mail
	// (case-insensitively) exists; ErrInvalid when ID or Email is empty or
	// CreatedAt is zero.
	CreateUser(ctx context.Context, u model.User) error
	// GetUser returns a user. Errors: ErrNotFound.
	GetUser(ctx context.Context, id model.UserID) (model.User, error)
	// GetUserByEmail returns the user with the address, compared
	// case-insensitively. Errors: ErrNotFound.
	GetUserByEmail(ctx context.Context, email string) (model.User, error)
	// MarkEmailVerified sets EmailVerifiedAt to at unless it is already
	// set. Errors: ErrNotFound.
	MarkEmailVerified(ctx context.Context, id model.UserID, at time.Time) error
	// ChangePassword atomically sets PasswordHash and PasswordChangedAt,
	// revokes every live session of the user at at and consumes every
	// unused password-reset and second-step token of the user. Errors:
	// ErrNotFound; ErrInvalid for an empty hash or a zero at.
	ChangePassword(ctx context.Context, id model.UserID, hash string, at time.Time) error
	// PutPendingTOTP stores a sealed secret awaiting confirmation. Errors:
	// ErrNotFound; ErrConflict when TOTP is already enabled; ErrInvalid for
	// an empty secret.
	PutPendingTOTP(ctx context.Context, id model.UserID, sealed []byte) error
	// EnableTOTP confirms the pending secret: it sets TOTPEnabledAt to at
	// and TOTPLastStep to step and replaces the user's recovery codes with
	// codeHashes, atomically. Errors: ErrNotFound; ErrConflict when no
	// pending secret exists or TOTP is already enabled; ErrInvalid for a
	// zero at or a hash that is not model.TokenHashLen bytes.
	EnableTOTP(ctx context.Context, id model.UserID, step int64, at time.Time, codeHashes [][]byte) error
	// DisableTOTP clears the secret, TOTPEnabledAt and TOTPLastStep, and
	// the recovery codes unless the user has a passkey (the codes are then
	// still the way back in when the passkey is lost). Errors: ErrNotFound.
	DisableTOTP(ctx context.Context, id model.UserID) error
	// AdvanceTOTPStep records step as the last accepted TOTP step only if
	// it is greater than the stored one (atomic compare-and-set), so a code
	// is accepted at most once. Errors: ErrNotFound; ErrConflict when step
	// is not greater (a replay) or TOTP is not enabled.
	AdvanceTOTPStep(ctx context.Context, id model.UserID, step int64) error
	// UseRecoveryCode marks the user's unused code with hash used at at.
	// Errors: ErrNotFound when there is no such unused code.
	UseRecoveryCode(ctx context.Context, id model.UserID, hash []byte, at time.Time) error
	// CountRecoveryCodes returns the user's unused recovery codes.
	CountRecoveryCodes(ctx context.Context, id model.UserID) (int, error)

	// CreateSession stores s. Errors: ErrNotFound when the user does not
	// exist; ErrConflict when the ID or token hash exists; ErrInvalid for
	// an empty ID, a token hash that is not model.TokenHashLen bytes, or a
	// zero CreatedAt, IdleExpiresAt or AbsoluteExpiresAt.
	CreateSession(ctx context.Context, s model.Session) error
	// GetSessionByTokenHash returns the session, live or not. Errors:
	// ErrNotFound.
	GetSessionByTokenHash(ctx context.Context, hash []byte) (model.Session, error)
	// TouchSession sets LastSeenAt to at and IdleExpiresAt to idleExpires
	// (never past AbsoluteExpiresAt) on an unrevoked session. Errors:
	// ErrNotFound (also for a revoked session).
	TouchSession(ctx context.Context, id model.SessionID, at, idleExpires time.Time) error
	// ListSessions returns the user's unrevoked sessions that have not
	// expired at now, newest first, at most MaxUserSessions.
	ListSessions(ctx context.Context, userID model.UserID, now time.Time) ([]model.Session, error)
	// RevokeSession revokes one of the user's sessions at at (revoking a
	// revoked session keeps the first time). Errors: ErrNotFound, also
	// when the session belongs to another user.
	RevokeSession(ctx context.Context, userID model.UserID, id model.SessionID, at time.Time) error
	// RevokeUserSessions revokes every unrevoked session of the user at at
	// and returns how many it revoked.
	RevokeUserSessions(ctx context.Context, userID model.UserID, at time.Time) (int, error)

	// CreateToken stores t. Errors: ErrNotFound when the user does not
	// exist; ErrConflict when the hash exists; ErrInvalid for an unknown
	// purpose, a hash that is not model.TokenHashLen bytes, or a zero
	// CreatedAt or ExpiresAt.
	CreateToken(ctx context.Context, t model.IdentityToken) error
	// GetToken returns the token of purpose with hash if it is usable at
	// now, without consuming it. Errors: ErrNotFound for an unknown, used,
	// expired or other-purpose token.
	GetToken(ctx context.Context, purpose model.TokenPurpose, hash []byte, now time.Time) (model.IdentityToken, error)
	// ConsumeToken marks the token used at now and returns it, atomically:
	// of concurrent calls exactly one succeeds. Errors: ErrNotFound for an
	// unknown, used, expired or other-purpose token.
	ConsumeToken(ctx context.Context, purpose model.TokenPurpose, hash []byte, now time.Time) (model.IdentityToken, error)

	// CreatePasskey stores p and sets the user's PasskeyEnabled, atomically
	// (the user's row is locked, so concurrent calls cannot exceed the
	// limit). Errors: ErrNotFound when the user does not exist; ErrConflict
	// when the ID or the credential ID exists, or the user already has
	// model.MaxPasskeysPerUser passkeys; ErrInvalid for an empty ID, a
	// credential ID, public key or name that is empty (or a name longer than
	// model.MaxPasskeyNameLen), a zero CreatedAt, or a recovery code hash
	// that is not model.TokenHashLen bytes. A non-empty recoveryCodeHashes
	// replaces the user's recovery codes in the same transaction: the
	// caller passes it when this passkey is the user's first second factor.
	CreatePasskey(ctx context.Context, p model.Passkey, recoveryCodeHashes [][]byte) error
	// GetPasskeyByCredentialID returns the passkey whose authenticator
	// credential ID is credentialID, whoever owns it. Errors: ErrNotFound.
	GetPasskeyByCredentialID(ctx context.Context, credentialID []byte) (model.Passkey, error)
	// ListPasskeys returns the user's passkeys, oldest first, at most
	// model.MaxPasskeysPerUser.
	ListPasskeys(ctx context.Context, userID model.UserID) ([]model.Passkey, error)
	// DeletePasskey removes one of the user's passkeys and, when it was the
	// last, clears the user's PasskeyEnabled, atomically. Errors:
	// ErrNotFound, also when the passkey belongs to another user.
	DeletePasskey(ctx context.Context, userID model.UserID, id model.PasskeyID) error
	// RecordPasskeyUse records a successful sign-in at at: it sets
	// LastUsedAt and BackupState and advances SignCount to signCount only
	// if signCount is greater than the stored one, or both are zero
	// (authenticators without a counter report 0). It is an atomic
	// compare-and-set, so a replayed or cloned authenticator is refused.
	// Errors: ErrNotFound; ErrConflict when the counter did not advance.
	RecordPasskeyUse(ctx context.Context, id model.PasskeyID, signCount uint32, backupState bool, at time.Time) error
	// FlagPasskeyClone records at as CloneSuspectedAt, keeping the first
	// time. Errors: ErrNotFound.
	FlagPasskeyClone(ctx context.Context, id model.PasskeyID, at time.Time) error
	// CreatePasskeyChallenge stores c and deletes every challenge that
	// expired before c.CreatedAt. Errors: ErrNotFound when UserID is set and
	// does not exist; ErrConflict when the hash exists; ErrInvalid for an
	// unknown purpose, a hash that is not model.TokenHashLen bytes, empty
	// SessionData or a zero CreatedAt or ExpiresAt.
	CreatePasskeyChallenge(ctx context.Context, c model.PasskeyChallenge) error
	// ConsumePasskeyChallenge deletes the challenge of purpose with hash and
	// returns it, atomically: of concurrent calls exactly one succeeds, so a
	// challenge answers once. Errors: ErrNotFound for an unknown, used,
	// expired (at now) or other-purpose challenge.
	ConsumePasskeyChallenge(ctx context.Context, purpose model.PasskeyPurpose, hash []byte, now time.Time) (model.PasskeyChallenge, error)

	// CreateOrganization stores org and owner (its first membership, for
	// org.ID) atomically: either both exist afterwards or neither does.
	// Errors: ErrConflict when the organization ID or slug exists;
	// ErrNotFound when the owner's user does not exist; ErrInvalid as for
	// OrganizationStore.CreateOrganization and AddMembership, or when
	// owner.OrgID is not org.ID.
	CreateOrganization(ctx context.Context, org model.Organization, owner model.Membership) error
	// AddMembership stores m. Errors: ErrNotFound when the user or the
	// organization does not exist; ErrConflict when the user is already a
	// member; ErrInvalid for an empty OrgID or UserID, an unknown role or a
	// zero CreatedAt.
	AddMembership(ctx context.Context, m model.Membership) error
	// GetMembership returns the user's membership in orgID. Errors:
	// ErrNotFound.
	GetMembership(ctx context.Context, orgID model.OrgID, userID model.UserID) (model.Membership, error)
	// ListUserMemberships returns the user's memberships, oldest first, at
	// most MaxUserMemberships.
	ListUserMemberships(ctx context.Context, userID model.UserID) ([]model.Membership, error)
	// ListMembers returns orgID's members, oldest first (by CreatedAt, then
	// user ID), with their e-mail addresses.
	ListMembers(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Membership], error)
	// SetMemberRole changes the member's role on behalf of actor and
	// returns the membership. In one transaction it locks the actor's and
	// the member's rows and the organization's owners, then requires that
	// the actor is a member whose role has member:write and may manage both
	// the member's current role and role (model.Role.CanManage), and that
	// the last owner is not demoted. Errors: ErrNotFound when the member
	// does not exist; ErrPermissionDenied when the actor is not a member or
	// may not make the change; ErrConflict for the last owner; ErrInvalid
	// for an unknown role.
	SetMemberRole(ctx context.Context, orgID model.OrgID, actor, userID model.UserID, role model.Role) (model.Membership, error)
	// RemoveMember deletes the membership on behalf of actor, with the
	// checks of SetMemberRole made under the same locks; a member removing
	// themselves needs no scope. The last owner is never removed. Errors:
	// ErrNotFound; ErrPermissionDenied; ErrConflict for the last owner.
	RemoveMember(ctx context.Context, orgID model.OrgID, actor, userID model.UserID) error

	// CreateInvitation stores inv. Errors: ErrNotFound when the
	// organization or the inviting user does not exist; ErrConflict when
	// the ID or token hash exists; ErrInvalid for an empty ID, OrgID or
	// Email, an unknown role, a token hash that is not model.TokenHashLen
	// bytes, or a zero CreatedAt or ExpiresAt.
	CreateInvitation(ctx context.Context, inv model.Invitation) error
	// ListInvitations returns orgID's invitations still pending at now,
	// newest first, at most MaxPendingInvitations.
	ListInvitations(ctx context.Context, orgID model.OrgID, now time.Time) ([]model.Invitation, error)
	// RevokeInvitation withdraws a pending invitation of orgID at at.
	// Errors: ErrNotFound (also when it is no longer pending).
	RevokeInvitation(ctx context.Context, orgID model.OrgID, id model.InvitationID, at time.Time) error
	// AcceptInvitation atomically consumes the invitation with tokenHash
	// (pending at now and addressed to email, compared case-insensitively)
	// and adds userID as a member with the invitation's role. Errors:
	// ErrNotFound for an unknown, used, revoked, expired or
	// other-address invitation (nothing changes); ErrConflict when the
	// user is already a member (the invitation stays pending).
	AcceptInvitation(ctx context.Context, tokenHash []byte, userID model.UserID, email string, now time.Time) (model.Membership, error)

	// AppendIdentityEvent stores e. Errors: ErrConflict when e.ID exists;
	// ErrInvalid for a nil ID, an empty Action or a zero OccurredAt.
	AppendIdentityEvent(ctx context.Context, e model.IdentityEvent) error
	// EraseUser erases a console user's account atomically
	// (docs/COMPLIANCE.md section 2): their memberships, sessions, tokens,
	// recovery codes, passkeys, second factor, password and the invitations
	// to their address are removed, and the address is replaced by
	// placeholder, which frees it. The user row and the identity events stay
	// under the opaque user ID. Errors: ErrNotFound; ErrConflict when the
	// user is the last owner of an organization; ErrInvalid for an empty
	// placeholder.
	EraseUser(ctx context.Context, id model.UserID, placeholder string) error
	// ListIdentityEvents returns the user's events, newest first.
	ListIdentityEvents(ctx context.Context, userID model.UserID, page model.PageRequest) (model.Page[model.IdentityEvent], error)
}
