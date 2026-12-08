-- name: ListEgressIPs :many
-- The platform inventory through the SECURITY DEFINER function. Missing
-- times are the epoch and a missing day is empty (the driver maps both to
-- zero times).
SELECT e.id::uuid AS id, host(e.ip)::text AS ip, e.pool::text AS pool, e.hostname::text AS hostname,
       e.status::text AS status,
       COALESCE(e.warmup_started_at, 'epoch'::timestamptz)::timestamptz AS warmup_started_at,
       e.warmup_stage::bigint AS warmup_stage,
       COALESCE(to_char(e.stage_day, 'YYYY-MM-DD'), '')::text AS stage_day,
       e.updated_at::timestamptz AS updated_at
FROM concord_list_egress_ips(@row_limit::bigint) AS e
LIMIT @row_limit::bigint;

-- name: PutEgressIP :exec
SELECT concord_put_egress_ip(
    @id::uuid, CAST(@ip::text AS inet), @pool::text, @hostname::text, @status::text,
    sqlc.narg('warmup_started_at')::timestamptz, @warmup_stage::bigint,
    CAST(sqlc.narg('stage_day')::text AS date), @updated_at::timestamptz);

-- name: DecideEgressWarmup :one
SELECT concord_decide_egress_warmup(
    @id::uuid, CAST(@day::text AS date), @from_stage::bigint, @to_stage::bigint,
    @status::text, @verdict::text, @daily_cap::bigint, @delivered::bigint, @bounced::bigint,
    @hard_bounced::bigint, @complained::bigint, @deferred::bigint, @decided_at::timestamptz)::boolean AS decided;
