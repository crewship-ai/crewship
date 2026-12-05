-- Credentials v2, third security review #5: a routine http step sends a
-- vault credential (credential_ref, selected by type) from crewshipd to the
-- step's URL. A MANAGER may author or import routines, so the step chooses
-- where a secret goes. It is now sent only to a destination an OWNER/ADMIN
-- approved: this routine step (a row here), or, except for a SEALED
-- credential, a host in the credential's allowed_hosts.
--
-- One row approves one saved routine sending one credential (credential_id,
-- fourth security review #4: the credential the step resolved to when the
-- admin approved it, not any credential of its type) with one step
-- credential definition: credential_type (the credential_ref type, trimmed
-- and lower-cased), url_template (the step's URL exactly as written, before
-- rendering) and how the value is injected (inject_as, header_name,
-- query_name, as written). The runtime also requires the destination the
-- admin saw: the origin the URL names literally; a templated origin needs
-- the credential's allowed_hosts as well (fourth security review #3).
-- definition_hash records the routine version the admin approved.
--
-- An OWNER/ADMIN saving, importing, approving or enabling (with the
-- definition hash they reviewed) or rolling back the routine records its
-- steps. A non-admin change to a step's credential definition, a different
-- credential of the same type (a newer key, another author crew) or a
-- deleted credential makes a key no row approves.
--
-- credential_id has no foreign key on purpose: a routines-only backup
-- restores without the credentials, and a row for a credential that is not
-- there approves nothing. Fork remaps it (internal/backup/remap.go).
--
-- Backfill: every http credential step in a routine version authored by a
-- user who is an OWNER or ADMIN of the routine's workspace now, bound to the
-- credential the runtime resolves for it now (same selection as
-- pipeline.NewVaultCredentialResolver: the routine's workspace, by type or
-- by name, ACTIVE, not deleted, not an endpoint-backed LLM credential,
-- author-crew links first, then unlinked workspace-shared rows, newest
-- first). A step with no such credential stays unapproved. Routines only a
-- MANAGER, an agent or an import authored stay unapproved until an
-- OWNER/ADMIN saves or approves them. Idempotent (IF NOT EXISTS, OR IGNORE);
-- invalid JSON is skipped rather than failing the upgrade.
CREATE TABLE IF NOT EXISTS routine_http_credential_approvals (
    pipeline_id     TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    workspace_id    TEXT NOT NULL,
    credential_id   TEXT NOT NULL DEFAULT '',
    credential_type TEXT NOT NULL,
    url_template    TEXT NOT NULL,
    inject_as       TEXT NOT NULL DEFAULT '',
    header_name     TEXT NOT NULL DEFAULT '',
    query_name      TEXT NOT NULL DEFAULT '',
    step_id         TEXT,
    definition_hash TEXT,
    approved_by     TEXT NOT NULL,
    approved_at     TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, credential_id, credential_type, url_template, inject_as, header_name, query_name)
);
CREATE INDEX IF NOT EXISTS idx_routine_http_credential_approvals_ws ON routine_http_credential_approvals (workspace_id);

WITH steps AS (
    SELECT p.id AS pipeline_id, p.workspace_id, COALESCE(p.author_crew_id, '') AS author_crew_id,
           TRIM(json_extract(t.value, '$.credential_ref.type')) AS ref,
           json_extract(t.value, '$.url') AS url_template,
           COALESCE(json_extract(t.value, '$.credential_ref.inject_as'), '') AS inject_as,
           COALESCE(json_extract(t.value, '$.credential_ref.header_name'), '') AS header_name,
           COALESCE(json_extract(t.value, '$.credential_ref.query_name'), '') AS query_name,
           v.definition_hash, v.author_id
    FROM pipeline_versions v
    JOIN pipelines p ON p.id = v.pipeline_id
    JOIN workspace_members m ON m.workspace_id = p.workspace_id AND m.user_id = v.author_id AND m.role IN ('OWNER', 'ADMIN')
    JOIN json_tree(CASE WHEN json_valid(v.definition_json) THEN v.definition_json ELSE '{}' END) t
    WHERE v.author_type = 'user'
      AND t.type = 'object'
      AND json_type(t.value, '$.url') = 'text'
      AND json_type(t.value, '$.credential_ref.type') = 'text'
      AND TRIM(json_extract(t.value, '$.credential_ref.type')) <> ''
),
resolved AS (
    SELECT s.*, (
        SELECT c.id FROM credentials c
        WHERE c.workspace_id = s.workspace_id
          AND CASE WHEN LOWER(SUBSTR(s.ref, 1, 5)) = 'name.' AND LENGTH(TRIM(SUBSTR(s.ref, 6))) > 0
                   THEN c.name = TRIM(SUBSTR(s.ref, 6))
                   ELSE UPPER(c.type) = UPPER(s.ref) END
          AND UPPER(COALESCE(c.provider, '')) NOT IN ('AWS_BEDROCK', 'OPENAI_COMPAT')
          AND c.status = 'ACTIVE' AND c.deleted_at IS NULL
          AND (
            EXISTS (SELECT 1 FROM credential_crews cc
                    JOIN crews cr ON cr.id = cc.crew_id AND cr.workspace_id = c.workspace_id AND cr.deleted_at IS NULL
                    WHERE cc.credential_id = c.id AND cc.crew_id = s.author_crew_id)
            OR (c.scope = 'WORKSPACE' AND COALESCE(c.crew_id, '') = ''
                AND NOT EXISTS (SELECT 1 FROM credential_crews cc WHERE cc.credential_id = c.id))
          )
        ORDER BY EXISTS (SELECT 1 FROM credential_crews cc
                         JOIN crews cr ON cr.id = cc.crew_id AND cr.workspace_id = c.workspace_id AND cr.deleted_at IS NULL
                         WHERE cc.credential_id = c.id AND cc.crew_id = s.author_crew_id) DESC,
                 c.created_at DESC, c.id
        LIMIT 1
    ) AS credential_id
    FROM steps s
)
INSERT OR IGNORE INTO routine_http_credential_approvals
    (pipeline_id, workspace_id, credential_id, credential_type, url_template, inject_as, header_name, query_name,
     step_id, definition_hash, approved_by, approved_at)
SELECT pipeline_id, workspace_id, credential_id, LOWER(ref), url_template, inject_as, header_name, query_name,
       NULL, definition_hash, author_id, datetime('now')
FROM resolved
WHERE credential_id IS NOT NULL;
