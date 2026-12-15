-- name: LockOrgTemplates :exec
-- Serializes template creates of one organization until the transaction
-- ends, so the count before an insert cannot go stale (the limit of
-- ports.MaxTemplates).
SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended(@lock_key::text, 0));

-- name: CountTemplates :one
SELECT count(*) FROM templates WHERE org_id = @org_id;

-- name: CreateTemplate :exec
INSERT INTO templates (id, org_id, slug, name, stream, created_at)
VALUES (@id, @org_id, @slug, @name, @stream, @created_at);

-- name: GetTemplate :one
SELECT t.id, t.org_id, t.slug::text AS slug, t.name, t.stream, t.active_version_id, t.created_at,
       COALESCE(v.version_num, 0)::integer AS active_version
FROM templates AS t
LEFT JOIN template_versions AS v ON v.org_id = t.org_id AND v.template_id = t.id AND v.id = t.active_version_id
WHERE t.org_id = @org_id AND t.id = @id;

-- name: GetTemplateBySlug :one
SELECT t.id, t.org_id, t.slug::text AS slug, t.name, t.stream, t.active_version_id, t.created_at,
       COALESCE(v.version_num, 0)::integer AS active_version
FROM templates AS t
LEFT JOIN template_versions AS v ON v.org_id = t.org_id AND v.template_id = t.id AND v.id = t.active_version_id
WHERE t.org_id = @org_id AND t.slug = @slug::citext;

-- name: ListTemplates :many
SELECT t.id, t.org_id, t.slug::text AS slug, t.name, t.stream, t.active_version_id, t.created_at,
       COALESCE(v.version_num, 0)::integer AS active_version
FROM templates AS t
LEFT JOIN template_versions AS v ON v.org_id = t.org_id AND v.template_id = t.id AND v.id = t.active_version_id
WHERE t.org_id = @org_id
  AND (t.created_at, t.id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY t.created_at DESC, t.id DESC
LIMIT @row_limit;

-- name: RenameTemplate :execrows
UPDATE templates SET name = @name WHERE org_id = @org_id AND id = @id;

-- name: DeleteTemplate :execrows
DELETE FROM templates WHERE org_id = @org_id AND id = @id;

-- name: LockTemplate :one
-- Row lock that serializes the version inserts of one template, so the
-- number computed by NextTemplateVersion cannot be taken twice.
SELECT id FROM templates WHERE org_id = @org_id AND id = @id FOR UPDATE;

-- name: NextTemplateVersion :one
SELECT (COALESCE(max(version_num), 0) + 1)::integer AS next_number, count(*) AS version_count
FROM template_versions
WHERE org_id = @org_id AND template_id = @template_id;

-- name: CreateTemplateVersion :exec
INSERT INTO template_versions (id, org_id, template_id, version_num, subject_liquid, mjml_source, compiled_html,
                               plain_text, required_vars, created_at)
VALUES (@id, @org_id, @template_id, @version_num, @subject_liquid, sqlc.narg('mjml_source'), @compiled_html,
        @plain_text, @required_vars, @created_at);

-- name: GetTemplateVersion :one
SELECT id, org_id, template_id, version_num, subject_liquid, mjml_source, compiled_html, plain_text,
       required_vars, created_at
FROM template_versions
WHERE org_id = @org_id AND template_id = @template_id AND version_num = @version_num;

-- name: GetTemplateVersionByID :one
SELECT id, org_id, template_id, version_num, subject_liquid, mjml_source, compiled_html, plain_text,
       required_vars, created_at
FROM template_versions
WHERE org_id = @org_id AND id = @id;

-- name: ListTemplateVersions :many
SELECT id, org_id, template_id, version_num, subject_liquid, mjml_source, compiled_html, plain_text,
       required_vars, created_at
FROM template_versions
WHERE org_id = @org_id AND template_id = @template_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: ActivateTemplateVersion :execrows
UPDATE templates AS t
SET active_version_id = v.id
FROM template_versions AS v
WHERE t.org_id = @org_id AND t.id = @id
  AND v.org_id = t.org_id AND v.template_id = t.id AND v.version_num = @version_num;
