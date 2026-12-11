-- CNAME-delegated DKIM (docs/DNS.md, "CNAME-delegated DKIM"): where a
-- domain's DKIM key records are published. 'direct' is the TXT records the
-- customer publishes at <selector>._domainkey.<domain>; 'delegated' is a
-- CNAME the customer publishes once per selector, pointing into the
-- platform's _dk zone, where Concord publishes and rotates the keys.
--
-- Expand only: one NOT NULL column with a constant default, which
-- PostgreSQL stores in the catalog without rewriting the table. Every row
-- that exists keeps 'direct'; new domains are created with the mode the
-- platform chooses (delegated when its _dk zone is configured). A replica
-- that still runs the previous release never writes the column and the
-- default applies; one that reads it before this migration ran is not
-- possible, because migrations run before the new release rolls out.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE domains ADD COLUMN IF NOT EXISTS dkim_mode text NOT NULL DEFAULT 'direct'
    CHECK (dkim_mode IN ('direct', 'delegated'));

-- +goose Down
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS dkim_mode;
