-- Dev-only: Stalwart's own database and role (compose.inbox.yaml). Stalwart
-- creates its tables itself. Its data never shares a database or role with
-- the Mail Core. The password is a public development value.
CREATE ROLE stalwart LOGIN PASSWORD 'stalwart_dev' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
CREATE DATABASE stalwart OWNER stalwart;
