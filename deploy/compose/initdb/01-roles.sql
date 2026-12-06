-- Dev-only bootstrap, run once by the postgres image as superuser against the
-- "concord" database. Passwords are public development values: never reuse them.
-- Production roles come from CloudNativePG + OpenBao (docs/DEPLOYMENT.md §5).

-- concord_migrator owns the schema and runs migrations (concord-core migrate
-- up). It needs CREATEROLE (not SUPERUSER) because the first migration creates
-- the NOLOGIN concord_platform role that owns the cross-tenant functions.
CREATE ROLE concord_migrator LOGIN PASSWORD 'concord_migrator_dev' NOSUPERUSER NOCREATEDB CREATEROLE NOBYPASSRLS;
-- concord_app serves traffic: not the table owner, no BYPASSRLS, so row-level
-- security always applies (data-access skill).
CREATE ROLE concord_app LOGIN PASSWORD 'concord_app_dev' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
-- concord_identity is the identity pool's role (CONCORD_IDENTITY_DATABASE_URL):
-- the only role that reaches the platform identity tables. Migration 00005
-- creates it NOLOGIN when absent and grants its privileges; development
-- makes it a login directly. It never gets BYPASSRLS.
CREATE ROLE concord_identity LOGIN PASSWORD 'concord_identity_dev' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;

ALTER DATABASE concord OWNER TO concord_migrator;
ALTER SCHEMA public OWNER TO concord_migrator;
REVOKE ALL ON DATABASE concord FROM PUBLIC;
GRANT CONNECT ON DATABASE concord TO concord_migrator, concord_app, concord_identity;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO concord_app;

-- Objects created later by the migrator are usable by the app role (RLS still applies).
ALTER DEFAULT PRIVILEGES FOR ROLE concord_migrator IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO concord_app;
ALTER DEFAULT PRIVILEGES FOR ROLE concord_migrator IN SCHEMA public
    GRANT USAGE, SELECT ON SEQUENCES TO concord_app;
ALTER DEFAULT PRIVILEGES FOR ROLE concord_migrator IN SCHEMA public
    GRANT EXECUTE ON FUNCTIONS TO concord_app;
