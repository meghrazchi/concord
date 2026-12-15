-- name: CreateCampaign :exec
INSERT INTO campaigns (id, org_id, domain_id, audience_id, name, template_slug, from_address, variables, status,
                       created_at, updated_at)
VALUES (@id, @org_id, @domain_id, @audience_id, @name, @template_slug, @from_address, @variables, 'draft',
        @created_at, @updated_at);

-- name: GetCampaign :one
SELECT id, org_id, domain_id, audience_id, schedule_id, name, template_slug, from_address, variables, status, cursor,
       failure_reason, total_count, sent_count, suppressed_count, skipped_count, scheduled_at, started_at,
       completed_at, created_at, updated_at
FROM campaigns
WHERE org_id = @org_id AND id = @id;

-- name: ListCampaigns :many
SELECT id, org_id, domain_id, audience_id, schedule_id, name, template_slug, from_address, variables, status, cursor,
       failure_reason, total_count, sent_count, suppressed_count, skipped_count, scheduled_at, started_at,
       completed_at, created_at, updated_at
FROM campaigns
WHERE org_id = @org_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: UpdateDraftCampaign :one
-- Only a draft changes: the status condition is the whole state check.
UPDATE campaigns
SET domain_id = @domain_id, audience_id = @audience_id, name = @name, template_slug = @template_slug,
    from_address = @from_address, variables = @variables, updated_at = @updated_at
WHERE org_id = @org_id AND id = @id AND status = 'draft'
RETURNING id, org_id, domain_id, audience_id, schedule_id, name, template_slug, from_address, variables, status, cursor,
       failure_reason, total_count, sent_count, suppressed_count, skipped_count, scheduled_at, started_at,
       completed_at, created_at, updated_at;

-- name: TransitionCampaign :one
-- One conditional update: the row moves only from one of the given statuses
-- and only to another one; the optional fields keep their value when null.
UPDATE campaigns
SET status = @to_status::text,
    schedule_id = COALESCE(sqlc.narg('schedule_id')::uuid, schedule_id),
    scheduled_at = COALESCE(sqlc.narg('scheduled_at')::timestamptz, scheduled_at),
    started_at = COALESCE(started_at, sqlc.narg('started_at')::timestamptz),
    completed_at = COALESCE(sqlc.narg('completed_at')::timestamptz, completed_at),
    failure_reason = sqlc.narg('failure_reason')::text,
    updated_at = @now
WHERE org_id = @org_id AND id = @id AND status = ANY(@from_statuses::text[]) AND status <> @to_status::text
RETURNING id, org_id, domain_id, audience_id, schedule_id, name, template_slug, from_address, variables, status, cursor,
       failure_reason, total_count, sent_count, suppressed_count, skipped_count, scheduled_at, started_at,
       completed_at, created_at, updated_at;

-- name: LockCampaignStatus :one
-- FOR UPDATE: a pause or cancel that updates the row waits until the batch
-- that read the status has committed.
SELECT status
FROM campaigns
WHERE org_id = @org_id AND id = @id
FOR UPDATE;

-- name: InsertCampaignRecipients :one
-- ON CONFLICT DO NOTHING is the idempotency of a fan-out batch: only rows
-- that were really inserted are counted, split by outcome in one row.
WITH inserted AS (
    INSERT INTO campaign_recipients (org_id, campaign_id, contact_id, outcome, reason, message_id, created_at)
    SELECT @org_id::uuid, @campaign_id::uuid, (@contact_ids::uuid[])[i], (@outcomes::text[])[i],
           NULLIF((@reasons::text[])[i], ''), NULLIF((@message_ids::text[])[i], '')::uuid, @created_at::timestamptz
    FROM generate_series(1, cardinality(@contact_ids::uuid[])) AS i
    ON CONFLICT (campaign_id, contact_id) DO NOTHING
    RETURNING outcome
)
SELECT count(*)::bigint AS total,
       count(*) FILTER (WHERE outcome = 'sent')::bigint AS sent,
       count(*) FILTER (WHERE outcome = 'suppressed')::bigint AS suppressed,
       count(*) FILTER (WHERE outcome = 'skipped')::bigint AS skipped
FROM inserted;

-- name: AddCampaignProgress :one
UPDATE campaigns
SET total_count = total_count + @added_total::bigint,
    sent_count = sent_count + @added_sent::bigint,
    suppressed_count = suppressed_count + @added_suppressed::bigint,
    skipped_count = skipped_count + @added_skipped::bigint,
    cursor = @cursor::text,
    updated_at = @now
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, domain_id, audience_id, schedule_id, name, template_slug, from_address, variables, status, cursor,
       failure_reason, total_count, sent_count, suppressed_count, skipped_count, scheduled_at, started_at,
       completed_at, created_at, updated_at;

-- name: ListCampaignRecipientOutcomes :many
SELECT contact_id, outcome, reason, message_id
FROM campaign_recipients
WHERE org_id = @org_id AND campaign_id = @campaign_id AND contact_id = ANY(@contact_ids::uuid[])
LIMIT 100;
