-- Single sign-on (ports.SSOStore), reached by the identity pool as
-- concord_identity through the identity_plane policy of both tables.

-- name: PutSSOConfig :exec
INSERT INTO org_sso_configs (org_id, issuer, client_id, client_secret_enc, email_domain, default_role, enabled,
                             trust_idp_mfa, updated_by, updated_at)
VALUES (@org_id, @issuer, @client_id, @client_secret_enc, @email_domain, @default_role, @enabled,
        @trust_idp_mfa, @updated_by, @updated_at)
ON CONFLICT (org_id) DO UPDATE SET
    issuer = EXCLUDED.issuer, client_id = EXCLUDED.client_id, client_secret_enc = EXCLUDED.client_secret_enc,
    email_domain = EXCLUDED.email_domain, default_role = EXCLUDED.default_role, enabled = EXCLUDED.enabled,
    trust_idp_mfa = EXCLUDED.trust_idp_mfa, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at;

-- name: GetSSOConfig :one
SELECT org_id, issuer, client_id, client_secret_enc, email_domain, default_role, enabled, trust_idp_mfa,
       updated_by, updated_at
FROM org_sso_configs
WHERE org_id = @org_id;

-- name: DeleteSSOConfig :execrows
DELETE FROM org_sso_configs WHERE org_id = @org_id;

-- name: ListSSOConfigsByEmailDomain :many
SELECT org_id, issuer, client_id, client_secret_enc, email_domain, default_role, enabled, trust_idp_mfa,
       updated_by, updated_at
FROM org_sso_configs
WHERE email_domain = @email_domain AND enabled
ORDER BY updated_at DESC, org_id
LIMIT @row_limit;

-- name: DeleteExpiredSSOLogins :exec
DELETE FROM org_sso_logins WHERE expires_at < @now;

-- name: CreateSSOLogin :exec
INSERT INTO org_sso_logins (state_hash, org_id, nonce, code_verifier, created_at, expires_at)
VALUES (@state_hash, @org_id, @nonce, @code_verifier, @created_at, @expires_at);

-- name: ConsumeSSOLogin :one
DELETE FROM org_sso_logins
WHERE state_hash = @state_hash AND expires_at > @now
RETURNING state_hash, org_id, nonce, code_verifier, created_at, expires_at;
