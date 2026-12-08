-- name: InsertFeedbackReport :exec
INSERT INTO feedback_reports (id, org_id, domain_id, kind, report_id, reporter, begin_at, end_at, day, received_at)
VALUES (@id, @org_id, @domain_id, @kind, @report_id, @reporter, @begin_at, @end_at, @day::date, @received_at);

-- name: InsertDMARCRows :exec
-- One statement for every row of a report: the arrays are zipped by unnest
-- (they have the same length). COPY is not used because it does not apply
-- row-level security.
INSERT INTO dmarc_report_rows (
    org_id, report_id, domain_id, day, source_ip, messages, dkim_pass, spf_pass, dmarc_pass,
    disposition_none, disposition_quarantine, disposition_reject)
SELECT @org_id::uuid, @report_id::uuid, @domain_id::uuid, @day::date,
       CAST(unnest(@source_ips::text[]) AS inet), unnest(@messages::bigint[]), unnest(@dkim_pass::bigint[]),
       unnest(@spf_pass::bigint[]), unnest(@dmarc_pass::bigint[]), unnest(@disposition_none::bigint[]),
       unnest(@disposition_quarantine::bigint[]), unnest(@disposition_reject::bigint[]);

-- name: InsertTLSRows :exec
INSERT INTO tls_report_rows (org_id, report_id, domain_id, day, policy_type, result_type, sessions)
SELECT @org_id::uuid, @report_id::uuid, @domain_id::uuid, @day::date,
       unnest(@policy_types::text[]), unnest(@result_types::text[]), unnest(@sessions::bigint[]);

-- name: CountFeedbackReports :one
SELECT count(*)::bigint AS reports
FROM feedback_reports
WHERE org_id = @org_id AND domain_id = @domain_id AND received_at >= @since;

-- name: CountFeedbackReportsInRange :one
SELECT count(*)::bigint AS reports
FROM feedback_reports
WHERE org_id = @org_id AND domain_id = @domain_id AND kind = @kind
  AND day BETWEEN @from_day::date AND @to_day::date;

-- name: ListFeedbackReporters :many
SELECT reporter
FROM feedback_reports
WHERE org_id = @org_id AND domain_id = @domain_id AND kind = @kind
  AND day BETWEEN @from_day::date AND @to_day::date
GROUP BY reporter
ORDER BY reporter COLLATE "C"
LIMIT @row_limit::bigint;

-- name: ListDMARCDays :many
SELECT day,
       sum(messages)::bigint AS messages, sum(dkim_pass)::bigint AS dkim_pass,
       sum(spf_pass)::bigint AS spf_pass, sum(dmarc_pass)::bigint AS dmarc_pass,
       sum(disposition_none)::bigint AS disposition_none,
       sum(disposition_quarantine)::bigint AS disposition_quarantine,
       sum(disposition_reject)::bigint AS disposition_reject
FROM dmarc_report_rows
WHERE org_id = @org_id AND domain_id = @domain_id AND day BETWEEN @from_day::date AND @to_day::date
GROUP BY day
ORDER BY day
LIMIT @row_limit::bigint;

-- name: ListDMARCSources :many
-- Per day, the per_day source IPs with the most messages (then by address).
SELECT s.day, s.ip, s.messages, s.dkim_pass, s.spf_pass, s.dmarc_pass,
       s.disposition_none, s.disposition_quarantine, s.disposition_reject
FROM (
    SELECT day, source_ip, host(source_ip)::text AS ip,
           sum(messages)::bigint AS messages, sum(dkim_pass)::bigint AS dkim_pass,
           sum(spf_pass)::bigint AS spf_pass, sum(dmarc_pass)::bigint AS dmarc_pass,
           sum(disposition_none)::bigint AS disposition_none,
           sum(disposition_quarantine)::bigint AS disposition_quarantine,
           sum(disposition_reject)::bigint AS disposition_reject,
           row_number() OVER (PARTITION BY day ORDER BY sum(messages) DESC, source_ip) AS rank
    FROM dmarc_report_rows
    WHERE org_id = @org_id AND domain_id = @domain_id AND day BETWEEN @from_day::date AND @to_day::date
    GROUP BY day, source_ip
) AS s
WHERE s.rank <= @per_day::bigint
ORDER BY s.day, s.messages DESC, s.source_ip
LIMIT @row_limit::bigint;

-- name: ListTLSResults :many
SELECT day, policy_type, result_type, sum(sessions)::bigint AS sessions
FROM tls_report_rows
WHERE org_id = @org_id AND domain_id = @domain_id AND day BETWEEN @from_day::date AND @to_day::date
GROUP BY day, policy_type, result_type
ORDER BY day, policy_type COLLATE "C", result_type COLLATE "C"
LIMIT @row_limit::bigint;

-- name: PurgeFeedbackReports :one
-- Cross-tenant through the SECURITY DEFINER function (the retention loop).
SELECT concord_purge_feedback_reports(@before_day::date, @row_limit::bigint)::bigint AS purged;
