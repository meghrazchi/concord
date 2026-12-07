-- Message body retention (docs/COMPLIANCE.md §3): the per-organization
-- transactional body retention, the purge record on messages, and the
-- cross-tenant function the body purge job runs in the Mail Core to find
-- the bodies that are due.
--
-- Expand only: one column on organizations with a constant default (no
-- table rewrite) and its CHECK (validated by a scan of the small
-- organizations table), one nullable body_purged_at column on
-- messages, narrow concord_platform policies and column grants, and one
-- SECURITY DEFINER function owned by concord_platform, like
-- concord_meter_usage of 00007. The partial index the function scans is
-- created concurrently in 00011.
--
-- The purge itself is two steps in the Mail Core: the body is deleted from
-- the blob store, then the message is marked (blob_key NULL,
-- body_purged_at set) by concord_app inside a tenant transaction. The
-- function only lists candidates: it locks and changes nothing, so
-- concord_platform gains read access only, and only to the columns it
-- needs (no addresses, no subjects).
--
-- A body is due when its retention has passed (transactional:
-- tx_body_purge_days, 0 to 90, default 30; marketing: 90 days) and no
-- recipient still waits for delivery (queued or deferred), or in any case
-- after 90 days, the hard ceiling of COMPLIANCE.md. Days are periods of
-- 24 hours.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- organizations is small (one row per tenant), so the CHECK is validated
-- in place with the column. smallint is enough: the CHECK bounds it to 90.
-- squawk-ignore prefer-bigint-over-smallint
ALTER TABLE organizations ADD COLUMN IF NOT EXISTS tx_body_purge_days smallint NOT NULL DEFAULT 30
    CONSTRAINT organizations_tx_body_purge_days_check CHECK (tx_body_purge_days BETWEEN 0 AND 90);

ALTER TABLE messages ADD COLUMN IF NOT EXISTS body_purged_at timestamptz;

-- Cross-tenant reads for the listing function only. messages already has
-- platform_meter_read (00007); concord_platform additionally reads
-- blob_key there, the retention of every organization and the status of
-- every recipient.
CREATE POLICY platform_purge_read ON organizations FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_purge_read ON message_recipients FOR SELECT TO concord_platform USING (true);

GRANT SELECT (blob_key) ON messages TO concord_platform;
GRANT SELECT (id, tx_body_purge_days) ON organizations TO concord_platform;
GRANT SELECT (org_id, message_id, status) ON message_recipients TO concord_platform;

-- Bodies due for purging across tenants (one tenant inside a tenant
-- transaction), oldest first, at most p_limit. Per organization and
-- stream it scans only the messages older than that stream's retention
-- (the partial index of 00011), so messages still inside their retention
-- are never read.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_purgeable_bodies(p_now timestamptz, p_limit bigint)
RETURNS TABLE (org_id uuid, message_id uuid, stream text, blob_key text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT c.org_id, c.id, c.stream, c.blob_key
    FROM public.organizations AS o
    CROSS JOIN LATERAL (
        VALUES ('transactional'::text, LEAST(o.tx_body_purge_days, 90)::int),
               ('marketing'::text, 90)
    ) AS r (stream, days)
    CROSS JOIN LATERAL (
        SELECT m.org_id, m.id, m.stream, m.blob_key, m.created_at
        FROM public.messages AS m
        WHERE m.org_id = o.id
          AND m.stream = r.stream
          AND m.blob_key IS NOT NULL
          AND m.created_at <= p_now - pg_catalog.make_interval(hours => 24 * r.days)
          AND (
              m.created_at <= p_now - pg_catalog.make_interval(hours => 24 * 90)
              OR NOT EXISTS (
                  SELECT 1 FROM public.message_recipients AS mr
                  WHERE mr.org_id = m.org_id AND mr.message_id = m.id
                    AND mr.status IN ('queued', 'deferred'))
          )
        ORDER BY m.created_at, m.id
        LIMIT p_limit
    ) AS c
    WHERE public.current_app_org_id() IS NULL OR o.id = public.current_app_org_id()
    ORDER BY c.created_at, c.id
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_purgeable_bodies(timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_purgeable_bodies(timestamptz, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_list_purgeable_bodies(timestamptz, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_purgeable_bodies(timestamptz, bigint);
REVOKE SELECT (org_id, message_id, status) ON message_recipients FROM concord_platform;
REVOKE SELECT (id, tx_body_purge_days) ON organizations FROM concord_platform;
REVOKE SELECT (blob_key) ON messages FROM concord_platform;
DROP POLICY IF EXISTS platform_purge_read ON message_recipients;
DROP POLICY IF EXISTS platform_purge_read ON organizations;
-- squawk-ignore ban-drop-column
ALTER TABLE messages DROP COLUMN IF EXISTS body_purged_at;
-- Drops its CHECK with it.
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS tx_body_purge_days;
