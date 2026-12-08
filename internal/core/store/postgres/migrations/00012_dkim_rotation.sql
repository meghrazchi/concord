-- Automatic DKIM key rotation (docs/DNS.md §2 "DKIM rotation", THREAT_MODEL
-- T3): the rotation times of every DKIM key and the cross-tenant scan the
-- DKIM rotator runs in the Mail Core.
--
-- Expand only: four nullable timestamp columns (no default, so no table
-- rewrite), private_key_sealed becomes nullable so the sealed key of a
-- retired key can be erased once it has left the DNS plan, one CHECK
-- constraint added NOT VALID (it holds for every new or updated row; the
-- existing rows satisfy it by construction, and a later migration may
-- validate it), one narrow policy and column grant, and one read-only
-- SECURITY DEFINER function owned by concord_platform, like the claim
-- functions of 00003 and 00007. The unique index that allows one pending
-- key per domain and algorithm is created concurrently in 00013.
--
-- Rows that exist before this migration keep activated_at NULL: their keys
-- sign since they were created, and the function falls back to created_at
-- (COALESCE), so no backfill UPDATE touches the table.
--
-- concord_platform reads only the key metadata (never public_key or
-- private_key_sealed): erased_at says whether a retired key still holds a
-- private key.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE dkim_keys ADD COLUMN IF NOT EXISTS activated_at timestamptz;
ALTER TABLE dkim_keys ADD COLUMN IF NOT EXISTS pending_verified_at timestamptz;
ALTER TABLE dkim_keys ADD COLUMN IF NOT EXISTS retired_at timestamptz;
ALTER TABLE dkim_keys ADD COLUMN IF NOT EXISTS erased_at timestamptz;
-- Relaxing NOT NULL is the expand step: every reader already handles a
-- key (the Go model and CHECK below allow an empty key only once erased),
-- the statement is idempotent, and goose runs this file in a transaction.
-- squawk-ignore ban-drop-not-null, prefer-robust-stmts
ALTER TABLE dkim_keys ALTER COLUMN private_key_sealed DROP NOT NULL;

-- An erased key is retired and holds no private key; every other key holds
-- one (the 00001 CHECK still rejects an empty one).
-- +goose StatementBegin
DO $con$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_constraint
        WHERE conname = 'dkim_keys_erased_check' AND conrelid = 'public.dkim_keys'::regclass
    ) THEN
        ALTER TABLE dkim_keys ADD CONSTRAINT dkim_keys_erased_check CHECK (
            (erased_at IS NULL AND private_key_sealed IS NOT NULL)
            OR (erased_at IS NOT NULL AND private_key_sealed IS NULL AND status = 'retired')
        ) NOT VALID;
    END IF;
END
$con$;
-- +goose StatementEnd

-- Cross-tenant access for the scan function only: concord_platform may read
-- the key metadata, nothing else (domains are readable since 00003).
CREATE POLICY platform_rotation_read ON dkim_keys FOR SELECT TO concord_platform USING (true);
GRANT SELECT (org_id, domain_id, status, created_at, activated_at, retired_at, erased_at)
    ON dkim_keys TO concord_platform;

-- DKIM rotation scan across tenants (one tenant inside a tenant
-- transaction): up to p_limit domain rows after p_after, by ID, with rotation
-- work. A domain is due when it has a pending key (advance it), a retired
-- key retired at or before p_retired_before that is not erased yet (erase
-- it), or when it is active with no pending key and its newest active key
-- signs since at or before p_active_before (start a rotation). It only
-- reads; the rotator decides and writes inside a tenant transaction.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_dkim_rotation_due(
    p_active_before timestamptz, p_retired_before timestamptz, p_after uuid, p_limit bigint)
RETURNS SETOF domains
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT d.*
    FROM public.domains AS d
    WHERE d.id > p_after
      AND (public.current_app_org_id() IS NULL OR d.org_id = public.current_app_org_id())
      AND (
        EXISTS (
            SELECT 1 FROM public.dkim_keys AS k
            WHERE k.org_id = d.org_id AND k.domain_id = d.id AND k.status = 'pending')
        OR EXISTS (
            SELECT 1 FROM public.dkim_keys AS k
            WHERE k.org_id = d.org_id AND k.domain_id = d.id AND k.status = 'retired'
              AND k.erased_at IS NULL AND k.retired_at <= p_retired_before)
        OR (d.status = 'active' AND (
            SELECT max(COALESCE(k.activated_at, k.created_at))
            FROM public.dkim_keys AS k
            WHERE k.org_id = d.org_id AND k.domain_id = d.id AND k.status = 'active') <= p_active_before)
      )
    ORDER BY d.id
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_dkim_rotation_due(timestamptz, timestamptz, uuid, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_dkim_rotation_due(timestamptz, timestamptz, uuid, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_dkim_rotation_due(timestamptz, timestamptz, uuid, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_dkim_rotation_due(timestamptz, timestamptz, uuid, bigint);
REVOKE SELECT (org_id, domain_id, status, created_at, activated_at, retired_at, erased_at)
    ON dkim_keys FROM concord_platform;
DROP POLICY IF EXISTS platform_rotation_read ON dkim_keys;
-- squawk-ignore ban-drop-constraint
ALTER TABLE dkim_keys DROP CONSTRAINT IF EXISTS dkim_keys_erased_check;
-- Erased keys cannot get their private key back: drop them before the
-- column is NOT NULL again.
DELETE FROM dkim_keys WHERE private_key_sealed IS NULL;
-- squawk-ignore prefer-robust-stmts, adding-not-nullable-field
ALTER TABLE dkim_keys ALTER COLUMN private_key_sealed SET NOT NULL;
-- squawk-ignore ban-drop-column
ALTER TABLE dkim_keys DROP COLUMN IF EXISTS erased_at;
-- squawk-ignore ban-drop-column
ALTER TABLE dkim_keys DROP COLUMN IF EXISTS retired_at;
-- squawk-ignore ban-drop-column
ALTER TABLE dkim_keys DROP COLUMN IF EXISTS pending_verified_at;
-- squawk-ignore ban-drop-column
ALTER TABLE dkim_keys DROP COLUMN IF EXISTS activated_at;
