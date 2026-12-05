-- Credentials v2, third security review #5: a routine http step sends a
-- vault credential (credential_ref, selected by type) from crewshipd to the
-- step's URL. A MANAGER may author or import routines, so the step chooses
-- where a secret goes. It is now sent only to a destination an OWNER/ADMIN
-- approved: this routine step (a row here), or, except for a SEALED
-- credential, a host in the credential's allowed_hosts.
--
-- One row approves one saved routine sending credential_type (the
-- credential_ref type, trimmed and lower-cased, as the resolver matches it)
-- to url_template (the step's URL exactly as written, before rendering).
-- An OWNER/ADMIN saving, importing, approving, enabling or rolling back the
-- routine records its steps. A non-admin change to a step's URL or
-- credential type makes a new key that no row approves.
--
-- Backfill: every http credential step in a routine version authored by a
-- user who is an OWNER or ADMIN of the routine's workspace now. Routines only
-- a MANAGER, an agent or an import authored stay unapproved until an
-- OWNER/ADMIN saves or approves them. Idempotent (IF NOT EXISTS, OR IGNORE);
-- invalid JSON is skipped rather than failing the upgrade.
CREATE TABLE IF NOT EXISTS routine_http_credential_approvals (
    pipeline_id     TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    workspace_id    TEXT NOT NULL,
    credential_type TEXT NOT NULL,
    url_template    TEXT NOT NULL,
    step_id         TEXT,
    approved_by     TEXT NOT NULL,
    approved_at     TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, credential_type, url_template)
);
CREATE INDEX IF NOT EXISTS idx_routine_http_credential_approvals_ws ON routine_http_credential_approvals (workspace_id);

INSERT OR IGNORE INTO routine_http_credential_approvals
    (pipeline_id, workspace_id, credential_type, url_template, step_id, approved_by, approved_at)
SELECT p.id, p.workspace_id,
       LOWER(TRIM(json_extract(t.value, '$.credential_ref.type'))),
       json_extract(t.value, '$.url'),
       NULL, v.author_id, datetime('now')
FROM pipeline_versions v
JOIN pipelines p ON p.id = v.pipeline_id
JOIN workspace_members m ON m.workspace_id = p.workspace_id AND m.user_id = v.author_id AND m.role IN ('OWNER', 'ADMIN')
JOIN json_tree(CASE WHEN json_valid(v.definition_json) THEN v.definition_json ELSE '{}' END) t
WHERE v.author_type = 'user'
  AND t.type = 'object'
  AND json_type(t.value, '$.url') = 'text'
  AND json_type(t.value, '$.credential_ref.type') = 'text'
  AND TRIM(json_extract(t.value, '$.credential_ref.type')) <> '';
