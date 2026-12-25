-- Two cross-tenant reads of the billing account service (ADR-027 addendum
-- 2026-12-24): the organizations that have no customer at the billing
-- provider yet (the provisioning backfill) and the customers of the
-- organizations that have a credit ledger (the reconciliation of the ledger
-- with the provider's customer balance). Both are SECURITY DEFINER functions
-- owned by concord_platform (ADR-003 addendum) that return IDs and opaque
-- references only. Inside a tenant transaction only that tenant is visible.
--
-- The function owner already reads billing_customers (00045), credit_ledger
-- (00047) and organizations.id (00010), and gains no privilege: it cannot
-- read deleted_at, so the core skips organizations awaiting deletion.
--
-- Expand only: two functions.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_unprovisioned_billing_organizations(p_provider text, p_after_org uuid, p_limit bigint)
RETURNS jsonb
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT COALESCE(jsonb_agg(page.id ORDER BY page.id), '[]'::jsonb)
    FROM (
        SELECT o.id
        FROM public.organizations AS o
        WHERE o.id > p_after_org
          AND (public.current_app_org_id() IS NULL OR o.id = public.current_app_org_id())
          AND NOT EXISTS (
              SELECT 1 FROM public.billing_customers AS c WHERE c.org_id = o.id AND c.provider = p_provider
          )
        ORDER BY o.id
        LIMIT p_limit
    ) AS page
$fn$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_credit_billing_customers(p_provider text, p_after_org uuid, p_limit bigint)
RETURNS jsonb
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT COALESCE(jsonb_agg(page ORDER BY page.org_id), '[]'::jsonb)
    FROM (
        SELECT c.org_id, c.customer_ref
        FROM public.billing_customers AS c
        WHERE c.provider = p_provider
          AND c.org_id > p_after_org
          AND (public.current_app_org_id() IS NULL OR c.org_id = public.current_app_org_id())
          AND EXISTS (SELECT 1 FROM public.credit_ledger AS l WHERE l.org_id = c.org_id)
        ORDER BY c.org_id
        LIMIT p_limit
    ) AS page
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_unprovisioned_billing_organizations(text, uuid, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_list_credit_billing_customers(text, uuid, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_unprovisioned_billing_organizations(text, uuid, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_list_credit_billing_customers(text, uuid, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_list_unprovisioned_billing_organizations(text, uuid, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_list_credit_billing_customers(text, uuid, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_credit_billing_customers(text, uuid, bigint);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_unprovisioned_billing_organizations(text, uuid, bigint);
