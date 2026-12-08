-- MTA-STS policy hosting (docs/DNS.md "MTA-STS"): the edge role of
-- concord-api serves https://mta-sts.<domain>/.well-known/mta-sts.txt, and
-- the Mail Core must find the domain by name before it knows the tenant.
--
-- Expand only: one SECURITY DEFINER function owned by concord_platform,
-- like concord_credential_by_key_id of 00001. It needs no new policy or
-- grant: concord_platform already reads domains (platform_reconcile_read
-- and the SELECT grant of 00003). It returns at most one row (the name is
-- unique, domains_name_key), changes nothing, and inside a tenant
-- transaction sees only that tenant's domain.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_domain_by_name(p_name text)
RETURNS SETOF domains
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT d.*
    FROM public.domains AS d
    WHERE d.name = p_name::public.citext
      AND (public.current_app_org_id() IS NULL OR d.org_id = public.current_app_org_id())
    LIMIT 1
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_domain_by_name(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_domain_by_name(text) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_domain_by_name(text) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_domain_by_name(text);
