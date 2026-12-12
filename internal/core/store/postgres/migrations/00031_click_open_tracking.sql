-- Click and open tracking (docs/DELIVERABILITY.md, "Click and open tracking").
-- Tracking is opt-in per domain and per message.
--
-- domains.tracking_enabled: the customer turned tracking on for the domain.
-- The core refuses to turn it on until links.<domain> is verified and
-- tracking_certificate_ready is true.
-- domains.tracking_certificate_ready: a certificate for links.<domain> is
-- installed. Set by platform staff (concordctl) until per-domain
-- certificate automation exists; never by the customer.
-- messages.tracking: the sender's choice for one message: NULL follows the
-- stream (marketing tracks on a domain that enabled it, transactional does
-- not), true asks for tracking, false switches it off.
--
-- Expand only: two NOT NULL columns with a constant default, which
-- PostgreSQL stores in the catalog without rewriting the table, and one
-- nullable column. Every row that exists keeps tracking off. A replica that
-- still runs the previous release never writes the columns and the defaults
-- apply.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE domains ADD COLUMN IF NOT EXISTS tracking_enabled boolean NOT NULL DEFAULT false;
ALTER TABLE domains ADD COLUMN IF NOT EXISTS tracking_certificate_ready boolean NOT NULL DEFAULT false;
ALTER TABLE messages ADD COLUMN IF NOT EXISTS tracking boolean;

-- +goose Down
-- squawk-ignore ban-drop-column
ALTER TABLE messages DROP COLUMN IF EXISTS tracking;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS tracking_certificate_ready;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS tracking_enabled;
