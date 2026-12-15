-- BIMI in the DNS plan (docs/DNS.md, "BIMI"): the customer's brand logo and
-- its optional VMC or CMC certificate, both HTTPS URLs that go into the
-- default._bimi.<domain> TXT record once DMARC is enforced. The core never
-- fetches either URL; it only validates their shape (domain.ValidateBIMIURL).
--
-- Expand only: two NOT NULL columns with a constant default, which
-- PostgreSQL stores in the catalog without rewriting the table. Every row
-- that exists keeps no BIMI ('' means not set). A replica that still runs
-- the previous release never writes the columns and the defaults apply.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE domains ADD COLUMN IF NOT EXISTS bimi_logo_url text NOT NULL DEFAULT ''
    CHECK (char_length(bimi_logo_url) <= 1024);
ALTER TABLE domains ADD COLUMN IF NOT EXISTS bimi_certificate_url text NOT NULL DEFAULT ''
    CHECK (char_length(bimi_certificate_url) <= 1024);

-- +goose Down
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS bimi_certificate_url;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS bimi_logo_url;
