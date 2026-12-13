-- Removals of a withdrawn credential's files from crew containers that are
-- not yet shown to be complete.
--
-- Deleting or revoking a credential, or narrowing its approved hosts, removes
-- its files from the crews that hold it. A removal is recorded here, one item
-- per crew, BEFORE it runs, and the item goes only when the removal is shown
-- to have run to exit 0 in that crew's container. Items are immutable and
-- each has its own id: a later withdrawal adds an item rather than replacing
-- one, so paths recorded earlier are never lost, and a removal deletes exactly
-- the items it ran, never one recorded after it read them. An item stays
-- when:
--   * the container is not running: what a run wrote under its HOME lives on
--     persistent storage and comes back with the container, so every crew
--     start runs the crew's rows before anything else executes in it;
--   * the removal failed or its result could not be read: repeating the
--     DELETE (or the revocation, or the approved-hosts change) runs it again.
-- Deleting a credential erases the links its file list is read from, so the
-- delete records its rows in its own transaction.
--
-- files is the JSON list of what to remove in that crew (agent and crew
-- slugs, slot names, credential type, field keys). It holds no secret values.
CREATE TABLE IF NOT EXISTS credential_file_cleanups (
    id            TEXT PRIMARY KEY,
    credential_id TEXT NOT NULL,
    crew_id       TEXT NOT NULL,
    workspace_id  TEXT NOT NULL,
    files         TEXT NOT NULL,
    created_at    TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_credential_file_cleanups_credential ON credential_file_cleanups(credential_id, crew_id);
CREATE INDEX IF NOT EXISTS idx_credential_file_cleanups_crew ON credential_file_cleanups(crew_id);
