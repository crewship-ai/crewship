-- Craft documents an agent created for a person in their private chat with it.
--
-- Whose document it is, and in which chat and by which agent it was made, is
-- artifact_project_origins, as for an App an agent created. This row keeps
-- what only a Craft document needs: the request that made it, so that the same
-- request never makes a second one, whether its first version is stored
-- ('preparing' until then), and whether the person turned the agent's edits of
-- it off (edits_off_at). A document may outlive its run and chat, so run_id is
-- no foreign key.
CREATE TABLE IF NOT EXISTS craft_agent_created_documents (
    page_id       TEXT NOT NULL PRIMARY KEY REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    run_id        TEXT NOT NULL,
    request_id    TEXT NOT NULL CHECK (length(request_id) BETWEEN 1 AND 128),
    params_sha256 TEXT NOT NULL CHECK (length(params_sha256) = 64),
    application   TEXT NOT NULL CHECK (application GLOB '[a-z]*craft' AND length(application) BETWEEN 6 AND 32 AND application NOT GLOB '*[^a-z0-9]*'),
    state         TEXT NOT NULL DEFAULT 'preparing' CHECK (state IN ('preparing', 'ready')),
    edits_off_at  TEXT,
    created_at    TEXT NOT NULL,
    ready_at      TEXT,
    UNIQUE (workspace_id, run_id, request_id)
);

-- How many artifacts one chat run may create is now a guard against a loop,
-- not a limit on work: 200 unless an administrator chose another number. The
-- first column's CHECK stops at 20 and cannot be changed in place, so the
-- number moves to a column of its own; NULL means the default. A workspace
-- that saved a number other than the earlier default (3) keeps it, and so does
-- one whose audit shows that an administrator lowered or raised it to 3.
ALTER TABLE workspace_artifact_creation_policy
 ADD COLUMN chat_run_create_cap INTEGER
 CHECK(chat_run_create_cap BETWEEN 1 AND 200);
UPDATE workspace_artifact_creation_policy SET chat_run_create_cap=chat_run_create_limit
 WHERE chat_run_create_limit<>3 OR EXISTS(SELECT 1 FROM audit_logs l
  WHERE l.workspace_id=workspace_artifact_creation_policy.workspace_id AND l.action='workspace.artifact_creation_policy.update'
  AND CASE WHEN json_valid(l.metadata) THEN json_extract(l.metadata,'$.previous.limits.chat_run_create_limit')<>3
   AND json_extract(l.metadata,'$.current.limits.chat_run_create_limit')=3 ELSE 0 END);
