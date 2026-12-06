-- Organization memberships and invitations (PLAN.md §3 block 2,
-- ports.IdentityStore). Both are tenant tables: ENABLE and FORCE ROW LEVEL
-- SECURITY with the usual tenant_isolation policy, under which concord_app
-- may only read its tenant's rows (SELECT only: memberships change through
-- the identity use cases). The identity plane (concord_identity) manages
-- them across organizations, because a user's memberships span tenants
-- (listing "my organizations", accepting an invitation); its policies are
-- scoped TO concord_identity and change nothing for concord_app.
--
-- PLAN.md's role list is kept: owner, admin, developer, marketer,
-- mailbox_user. Expand only: two new tables with their indexes (created in
-- this transaction, so they block nothing), policies and grants (including
-- INSERT on organizations for concord_identity).

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS org_members (
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    user_id             uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role                text NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'marketer', 'mailbox_user')),
    created_at          timestamptz NOT NULL,
    PRIMARY KEY (org_id, user_id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS org_members_org_created_idx ON org_members (org_id, created_at, user_id);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS org_members_user_idx ON org_members (user_id, created_at, org_id);

CREATE TABLE IF NOT EXISTS org_invitations (
    id                  uuid PRIMARY KEY,
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    email               citext NOT NULL CHECK (pg_catalog.length(email::text) BETWEEN 3 AND 254),
    role                text NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'marketer', 'mailbox_user')),
    token_hash          bytea NOT NULL CHECK (pg_catalog.octet_length(token_hash) = 32),
    invited_by          uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at          timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL,
    accepted_at         timestamptz,
    revoked_at          timestamptz,
    CONSTRAINT org_invitations_token_hash_key UNIQUE (token_hash)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS org_invitations_org_created_idx ON org_invitations (org_id, created_at DESC, id DESC);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS org_invitations_invited_by_idx ON org_invitations (invited_by);

-- goose runs the whole Up section in one transaction, which squawk cannot
-- see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_members ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_members FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_invitations ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_invitations FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON org_members
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON org_invitations
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY identity_plane ON org_members TO concord_identity USING (true) WITH CHECK (true);
CREATE POLICY identity_plane ON org_invitations TO concord_identity USING (true) WITH CHECK (true);

-- concord_app: read its tenant's rows only (the development database's
-- default privileges would grant it every DML).
REVOKE ALL ON org_members, org_invitations FROM concord_app;
REVOKE ALL ON org_members, org_invitations FROM PUBLIC;
GRANT SELECT ON org_members, org_invitations TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON org_members, org_invitations TO concord_identity;
-- A console sign-up creates its organization and owner membership in one
-- identity transaction, so concord_identity may insert organizations (in a
-- transaction bound to the new organization, which org_self requires). It
-- still cannot read, change or delete them.
GRANT INSERT ON organizations TO concord_identity;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

REVOKE INSERT ON organizations FROM concord_identity;

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS org_invitations;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS org_members;
