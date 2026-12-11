-- Removals of a deleted credential's files from running containers that have
-- not been shown to finish.
--
-- Deleting a credential erases the links that say which agents hold it, so
-- the files to remove are listed before the delete commits. When the removal
-- that follows cannot be shown to have reached every running container (an
-- exec failed or timed out, a run start was still writing the credential),
-- the list is kept here and a repeated DELETE of the same credential runs the
-- removal again. The row goes once a removal is shown to be complete.
--
-- files is the JSON list of what to remove (agent and crew slugs, slot names,
-- credential type, field keys). It holds no secret values.
CREATE TABLE IF NOT EXISTS credential_file_cleanups (
    credential_id TEXT PRIMARY KEY,
    workspace_id  TEXT NOT NULL,
    files         TEXT NOT NULL,
    created_at    TEXT NOT NULL
);
