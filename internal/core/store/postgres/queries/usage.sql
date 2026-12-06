-- name: MeterUsage :one
-- Cross-tenant through the SECURITY DEFINER function (the usage aggregator).
SELECT concord_meter_usage(@metered_at::timestamptz, @row_limit::bigint)::bigint[] AS metered;

-- name: ListUsage :many
SELECT org_id, day, stream, messages, accepted, rejected, suppressed, size_bytes,
       sent, delivered, deferred, bounced, complained
FROM usage_daily
WHERE org_id = @org_id
  AND day BETWEEN @from_day::date AND @to_day::date
  AND (@stream::text = '' OR stream = @stream::text)
ORDER BY day, stream
LIMIT @row_limit::bigint;
