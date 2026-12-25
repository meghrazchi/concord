-- The webhook event checks gain plan.changed (docs/API.md section 5). The
-- replacements are supersets of the checks of 00043, so no guarantee is lost.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_endpoints DROP CONSTRAINT IF EXISTS webhook_endpoints_events_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_endpoints ADD CONSTRAINT webhook_endpoints_events_check CHECK (
    pg_catalog.cardinality(events) > 0
    AND events <@ ARRAY[
        'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
        'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
        'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
        'domain.released', 'domain.taken_over', 'domain.ownership_lost',
        'sending.paused', 'sending.resumed',
        'plan.changed']::text[]) NOT VALID;
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS webhook_deliveries_event_type_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_deliveries ADD CONSTRAINT webhook_deliveries_event_type_check CHECK (event_type IN (
        'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
        'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
        'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
        'domain.released', 'domain.taken_over', 'domain.ownership_lost',
        'sending.paused', 'sending.resumed',
        'plan.changed')) NOT VALID;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_endpoints DROP CONSTRAINT IF EXISTS webhook_endpoints_events_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_endpoints ADD CONSTRAINT webhook_endpoints_events_check CHECK (
    pg_catalog.cardinality(events) > 0
    AND events <@ ARRAY[
        'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
        'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
        'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
        'domain.released', 'domain.taken_over', 'domain.ownership_lost',
        'sending.paused', 'sending.resumed']::text[]) NOT VALID;
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS webhook_deliveries_event_type_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_deliveries ADD CONSTRAINT webhook_deliveries_event_type_check CHECK (event_type IN (
        'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
        'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
        'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
        'domain.released', 'domain.taken_over', 'domain.ownership_lost',
        'sending.paused', 'sending.resumed')) NOT VALID;
