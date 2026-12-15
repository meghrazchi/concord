-- name: LockOrgSchedules :exec
-- Serializes schedule creates of one organization until the transaction ends,
-- so the count before an insert cannot go stale (the limit of
-- ports.MaxSchedulesPerOrganization).
SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended(@lock_key::text, 0));

-- name: CountUnfinishedSchedules :one
SELECT count(*) FROM schedules
WHERE org_id = @org_id AND status IN ('active', 'running', 'paused');

-- name: CreateSchedule :exec
INSERT INTO schedules (id, org_id, domain_id, kind, cron_expr, timezone, local_run_at, next_run_at, status,
                       payload_json, created_at, updated_at)
VALUES (@id, @org_id, @domain_id, @kind, sqlc.narg('cron_expr'), @timezone, sqlc.narg('local_run_at'), @next_run_at,
        'active', @payload_json, @created_at, @updated_at);

-- name: CreateScheduleSlots :exec
INSERT INTO schedule_slots (org_id, schedule_id, timezone, due_at)
SELECT @org_id::uuid, @schedule_id::uuid, unnest(@timezones::text[]), unnest(@due_ats::timestamptz[]);

-- name: GetSchedule :one
SELECT id, org_id, domain_id, kind, cron_expr, timezone, local_run_at, next_run_at, lease_epoch, lease_until,
       run_attempts, completed_epoch, status, payload_json, run_count, last_run_at, last_run_outcome,
       last_run_reason, created_at, updated_at
FROM schedules
WHERE org_id = @org_id AND id = @id;

-- name: ListSchedules :many
SELECT id, org_id, domain_id, kind, cron_expr, timezone, local_run_at, next_run_at, lease_epoch, lease_until,
       run_attempts, completed_epoch, status, payload_json, run_count, last_run_at, last_run_outcome,
       last_run_reason, created_at, updated_at
FROM schedules
WHERE org_id = @org_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: ListScheduleSlots :many
SELECT org_id, schedule_id, timezone, due_at, completed_at, completed_epoch
FROM schedule_slots
WHERE org_id = @org_id AND schedule_id = @schedule_id
ORDER BY due_at, timezone
LIMIT 200;

-- name: PauseSchedule :one
-- A running schedule is fenced out: the epoch grows and the lease ends.
UPDATE schedules
SET lease_epoch = CASE WHEN status = 'running' THEN lease_epoch + 1 ELSE lease_epoch END,
    run_attempts = CASE WHEN status = 'running' THEN 0 ELSE run_attempts END,
    lease_until = NULL,
    status = 'paused',
    updated_at = @now
WHERE org_id = @org_id AND id = @id AND status IN ('active', 'running')
RETURNING id, org_id, domain_id, kind, cron_expr, timezone, local_run_at, next_run_at, lease_epoch, lease_until,
          run_attempts, completed_epoch, status, payload_json, run_count, last_run_at, last_run_outcome,
          last_run_reason, created_at, updated_at;

-- name: ResumeSchedule :one
UPDATE schedules
SET status = 'active', next_run_at = @next_run_at, updated_at = @now
WHERE org_id = @org_id AND id = @id AND status = 'paused'
RETURNING id, org_id, domain_id, kind, cron_expr, timezone, local_run_at, next_run_at, lease_epoch, lease_until,
          run_attempts, completed_epoch, status, payload_json, run_count, last_run_at, last_run_outcome,
          last_run_reason, created_at, updated_at;

-- name: CancelSchedule :one
UPDATE schedules
SET lease_epoch = CASE WHEN status = 'running' THEN lease_epoch + 1 ELSE lease_epoch END,
    run_attempts = CASE WHEN status = 'running' THEN 0 ELSE run_attempts END,
    lease_until = NULL,
    status = 'canceled',
    updated_at = @now
WHERE org_id = @org_id AND id = @id AND status IN ('active', 'running', 'paused')
RETURNING id, org_id, domain_id, kind, cron_expr, timezone, local_run_at, next_run_at, lease_epoch, lease_until,
          run_attempts, completed_epoch, status, payload_json, run_count, last_run_at, last_run_outcome,
          last_run_reason, created_at, updated_at;

-- name: ClaimDueSchedules :many
-- Cross-tenant through the SECURITY DEFINER function (concord-scheduler).
SELECT id, org_id, kind, lease_epoch, next_run_at, lease_until, run_attempts
FROM concord_claim_due_schedules(@claimed_at::timestamptz, @lease_until::timestamptz, @row_limit::bigint)
LIMIT @row_limit::bigint;

-- name: RenewScheduleLease :execrows
UPDATE schedules
SET lease_until = @lease_until, updated_at = @now
WHERE org_id = @org_id AND id = @id AND lease_epoch = @epoch AND status = 'running';

-- name: LockScheduleRun :one
-- FOR SHARE: a concurrent pause or cancel (which updates the row) waits until
-- the slot completion that read the epoch has committed.
SELECT lease_epoch, status
FROM schedules
WHERE org_id = @org_id AND id = @id
FOR SHARE;

-- name: CompleteScheduleSlot :execrows
UPDATE schedule_slots
SET completed_at = COALESCE(completed_at, @now::timestamptz),
    completed_epoch = COALESCE(completed_epoch, @epoch::bigint)
WHERE org_id = @org_id AND schedule_id = @schedule_id AND timezone = @timezone;

-- name: CompleteScheduleRun :execrows
UPDATE schedules
SET status = @status,
    next_run_at = @next_run_at,
    lease_until = NULL,
    run_attempts = 0,
    completed_epoch = @epoch,
    run_count = run_count + 1,
    last_run_at = @completed_at,
    last_run_outcome = @outcome,
    last_run_reason = sqlc.narg('reason'),
    updated_at = @completed_at
WHERE org_id = @org_id AND id = @id AND lease_epoch = @epoch AND status = 'running';
