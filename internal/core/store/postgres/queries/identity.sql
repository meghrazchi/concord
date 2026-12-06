-- Console identity (ports.IdentityStore), reached by the identity pool as
-- concord_identity. Users, sessions, tokens and recovery codes are platform
-- tables without row-level security; org_members and org_invitations are
-- tenant tables whose identity_plane policy admits concord_identity.

-- name: CreateUser :exec
INSERT INTO users (id, email, password_hash, email_verified_at, created_at)
VALUES (@id, @email, @password_hash, @email_verified_at, @created_at);

-- name: GetUser :one
SELECT id, email, password_hash, email_verified_at, totp_secret_enc, totp_enabled_at, totp_last_step,
       password_changed_at, created_at
FROM users
WHERE id = @id;

-- name: GetUserByEmail :one
SELECT id, email, password_hash, email_verified_at, totp_secret_enc, totp_enabled_at, totp_last_step,
       password_changed_at, created_at
FROM users
WHERE email = @email;

-- name: MarkEmailVerified :execrows
UPDATE users SET email_verified_at = COALESCE(email_verified_at, @at)
WHERE id = @id;

-- name: SetPassword :execrows
UPDATE users SET password_hash = @password_hash, password_changed_at = @at
WHERE id = @id;

-- name: ConsumeCredentialTokens :exec
UPDATE user_tokens SET used_at = @at
WHERE user_id = @user_id AND used_at IS NULL AND purpose IN ('password_reset', 'mfa_login');

-- name: PutPendingTOTP :execrows
UPDATE users SET totp_secret_enc = @sealed
WHERE id = @id AND totp_enabled_at IS NULL;

-- name: UserExists :one
SELECT EXISTS (SELECT 1 FROM users WHERE id = @id);

-- name: EnableTOTP :execrows
UPDATE users SET totp_enabled_at = @at, totp_last_step = @step
WHERE id = @id AND totp_secret_enc IS NOT NULL AND totp_enabled_at IS NULL;

-- name: DeleteRecoveryCodes :exec
DELETE FROM user_recovery_codes WHERE user_id = @user_id;

-- name: InsertRecoveryCode :exec
INSERT INTO user_recovery_codes (user_id, code_hash, created_at)
VALUES (@user_id, @code_hash, @created_at);

-- name: DisableTOTP :execrows
UPDATE users SET totp_secret_enc = NULL, totp_enabled_at = NULL, totp_last_step = 0
WHERE id = @id;

-- name: AdvanceTOTPStep :execrows
UPDATE users SET totp_last_step = @step
WHERE id = @id AND totp_enabled_at IS NOT NULL AND totp_last_step < @step;

-- name: UseRecoveryCode :execrows
UPDATE user_recovery_codes SET used_at = @at
WHERE user_id = @user_id AND code_hash = @code_hash AND used_at IS NULL;

-- name: CountRecoveryCodes :one
SELECT count(*) FROM user_recovery_codes
WHERE user_id = @user_id AND used_at IS NULL;

-- name: CreateSession :exec
INSERT INTO user_sessions (id, user_id, token_hash, mfa_at, ip_address, user_agent, created_at, last_seen_at,
                           expires_at, absolute_expires_at)
VALUES (@id, @user_id, @token_hash, @mfa_at, @ip_address, @user_agent, @created_at, @last_seen_at,
        @expires_at, @absolute_expires_at);

-- name: GetSessionByTokenHash :one
SELECT id, user_id, token_hash, mfa_at, ip_address, user_agent, created_at, last_seen_at, expires_at,
       absolute_expires_at, revoked_at
FROM user_sessions
WHERE token_hash = @token_hash;

-- name: TouchSession :execrows
UPDATE user_sessions
SET last_seen_at = @at, expires_at = LEAST(@idle_expires::timestamptz, absolute_expires_at)
WHERE id = @id AND revoked_at IS NULL;

-- name: ListSessions :many
SELECT id, user_id, token_hash, mfa_at, ip_address, user_agent, created_at, last_seen_at, expires_at,
       absolute_expires_at, revoked_at
FROM user_sessions
WHERE user_id = @user_id AND revoked_at IS NULL AND expires_at > @now AND absolute_expires_at > @now
ORDER BY created_at DESC, id DESC
LIMIT @lim;

-- name: RevokeSession :execrows
UPDATE user_sessions SET revoked_at = COALESCE(revoked_at, @at)
WHERE id = @id AND user_id = @user_id;

-- name: RevokeUserSessions :execrows
UPDATE user_sessions SET revoked_at = @at
WHERE user_id = @user_id AND revoked_at IS NULL;

-- name: CreateToken :exec
INSERT INTO user_tokens (token_hash, user_id, purpose, created_at, expires_at)
VALUES (@token_hash, @user_id, @purpose, @created_at, @expires_at);

-- name: GetToken :one
SELECT token_hash, user_id, purpose, created_at, expires_at, used_at
FROM user_tokens
WHERE token_hash = @token_hash AND purpose = @purpose AND used_at IS NULL AND expires_at > @now;

-- name: ConsumeToken :one
UPDATE user_tokens SET used_at = @now
WHERE token_hash = @token_hash AND purpose = @purpose AND used_at IS NULL AND expires_at > @now
RETURNING token_hash, user_id, purpose, created_at, expires_at, used_at;

-- name: AddMembership :exec
INSERT INTO org_members (org_id, user_id, role, created_at)
VALUES (@org_id, @user_id, @role, @created_at);

-- name: GetMembership :one
SELECT m.org_id, m.user_id, u.email, m.role, m.created_at
FROM org_members AS m
JOIN users AS u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.user_id = @user_id;

-- name: ListUserMemberships :many
SELECT m.org_id, m.user_id, u.email, m.role, m.created_at
FROM org_members AS m
JOIN users AS u ON u.id = m.user_id
WHERE m.user_id = @user_id
ORDER BY m.created_at, m.org_id
LIMIT @lim;

-- name: ListMembers :many
SELECT m.org_id, m.user_id, u.email, m.role, m.created_at
FROM org_members AS m
JOIN users AS u ON u.id = m.user_id
WHERE m.org_id = @org_id AND (m.created_at, m.user_id) > (@after_at::timestamptz, @after_id::uuid)
ORDER BY m.created_at, m.user_id
LIMIT @lim;

-- name: LockMemberRole :one
SELECT role FROM org_members
WHERE org_id = @org_id AND user_id = @user_id
FOR UPDATE;

-- Locks every owner of the organization, so two concurrent demotions of the
-- last two owners serialize and the second sees the first.
-- name: LockOwners :many
SELECT user_id FROM org_members
WHERE org_id = @org_id AND role = 'owner'
ORDER BY user_id
LIMIT 100000
FOR UPDATE;

-- name: SetMemberRole :exec
UPDATE org_members SET role = @role
WHERE org_id = @org_id AND user_id = @user_id;

-- name: RemoveMember :exec
DELETE FROM org_members
WHERE org_id = @org_id AND user_id = @user_id;

-- name: CreateInvitation :exec
INSERT INTO org_invitations (id, org_id, email, role, token_hash, invited_by, created_at, expires_at)
VALUES (@id, @org_id, @email, @role, @token_hash, @invited_by, @created_at, @expires_at);

-- name: ListInvitations :many
SELECT id, org_id, email, role, token_hash, invited_by, created_at, expires_at, accepted_at, revoked_at
FROM org_invitations
WHERE org_id = @org_id AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > @now
ORDER BY created_at DESC, id DESC
LIMIT @lim;

-- name: RevokeInvitation :execrows
UPDATE org_invitations SET revoked_at = @at
WHERE id = @id AND org_id = @org_id AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > @at;

-- name: AcceptInvitation :one
UPDATE org_invitations SET accepted_at = @now
WHERE token_hash = @token_hash AND email = @email
  AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > @now
RETURNING org_id, role;

-- name: AppendIdentityEvent :exec
INSERT INTO identity_events (id, user_id, org_id, action, result, ip_address, request_id, occurred_at)
VALUES (@id, @user_id, @org_id, @action, @result, @ip_address, @request_id, @occurred_at);

-- name: ListIdentityEvents :many
SELECT id, user_id, org_id, action, result, ip_address, request_id, occurred_at
FROM identity_events
WHERE user_id = @user_id AND (occurred_at, id) < (@before_at::timestamptz, @before_id::uuid)
ORDER BY occurred_at DESC, id DESC
LIMIT @lim;
