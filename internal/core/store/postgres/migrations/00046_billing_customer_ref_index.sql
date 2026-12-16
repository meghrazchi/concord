-- A customer reference names one organization at its provider: a webhook
-- finds the organization by the reference (concord_find_billing_customer_org,
-- 00045), so two organizations must never hold the same one. The unique index
-- also serves that lookup. Built concurrently, so it runs outside a
-- transaction and blocks no writes; the retry handling is explained in 00004.

-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $drop$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_index AS i
        WHERE i.indexrelid = to_regclass('public.billing_customers_provider_ref_key') AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.billing_customers_provider_ref_key;
    END IF;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS billing_customers_provider_ref_key
    ON billing_customers (provider, customer_ref);
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS billing_customers_provider_ref_key;
RESET statement_timeout;
RESET lock_timeout;
