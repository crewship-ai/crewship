-- Which version of a routine a person approved. A version that needs a review
-- (it calls out, runs code, uses a credential, or an integration its crew does
-- not have) runs only with a row here that names the workspace, the routine,
-- the version number, the hash of its content and the crew it works in.
--
-- decision says what the row comes from: approved, version, published or
-- rollback, each by the person in approved_by. before_approvals marks the
-- version that was live when this table came: nobody's decision is known, so
-- it counts only while that version stays the live one. Older versions get no
-- row and are refused until somebody approves them.
--
-- Deleting a routine deletes its rows, so one created again under the same slug
-- starts without any. approved_by has no foreign key: the decision outlives
-- the account. Forward-only.
CREATE TABLE IF NOT EXISTS routine_version_approvals (
    pipeline_id     TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    workspace_id    TEXT NOT NULL,
    version         INTEGER NOT NULL,
    definition_hash TEXT NOT NULL,
    author_crew_id  TEXT NOT NULL DEFAULT '',
    decision        TEXT NOT NULL,
    approved_by     TEXT,
    approved_at     TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, version, definition_hash, author_crew_id)
);
CREATE INDEX IF NOT EXISTS idx_routine_version_approvals_ws ON routine_version_approvals (workspace_id);

INSERT OR IGNORE INTO routine_version_approvals
    (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
-- The version that holds the live content under the authority it is published
-- with. head_version can name another one in a routine from before a repeated
-- content moved it (#996).
SELECT id, workspace_id,
       COALESCE((SELECT v.version FROM pipeline_versions v
            WHERE v.pipeline_id = pipelines.id AND v.definition_hash = pipelines.definition_hash
              AND v.authority_fingerprint = pipelines.publication_authority_fingerprint), head_version),
       definition_hash, COALESCE(author_crew_id, ''), 'before_approvals', NULL, strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
FROM pipelines
WHERE deleted_at IS NULL AND COALESCE(status, 'active') = 'active';
