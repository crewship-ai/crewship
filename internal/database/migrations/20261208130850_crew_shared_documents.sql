-- Files from a chat shared with the crew (owner decision 2026-12-08).
--
-- A chat's text stays private to its audience. A file uploaded into it may be
-- shared with the crew of the chat's agent; the choice is made and stored at
-- upload time, so the rule an attachment follows is the one its uploader saw.
-- Attachments recorded before this migration keep shared_crew_id NULL and so
-- stay under their chat's rule until the owner decides a migration.
ALTER TABLE attachments ADD COLUMN shared_crew_id TEXT REFERENCES crews(id) ON DELETE SET NULL;

-- One native document per shared attachment. The Page stays owned by the
-- person who uploaded the file (who alone may delete, grant, share or
-- delegate it); this row is the workspace's own grant of content access to
-- the crew: open, edit (not for workspace VIEWERs), history and restore, and
-- only through the native Craft routes. It does not depend on its issuer
-- staying in the workspace, so the crew keeps the document when the uploader
-- leaves.
--
-- state: 'preparing' until the first version is published (the row then
-- binds the Page to the bytes it was made from: source_sha256 is the stored
-- attachment's digest, verified when the document is made); 'ready' after.
-- A 'preparing' row grants nothing.
CREATE TABLE IF NOT EXISTS crew_shared_documents (
    page_id       TEXT NOT NULL PRIMARY KEY REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    crew_id       TEXT NOT NULL REFERENCES crews(id) ON DELETE CASCADE,
    attachment_id TEXT UNIQUE REFERENCES attachments(id) ON DELETE SET NULL,
    source_sha256 TEXT NOT NULL CHECK (length(source_sha256) = 64),
    application   TEXT NOT NULL CHECK (application IN ('gridcraft', 'wordcraft')),
    state         TEXT NOT NULL DEFAULT 'preparing' CHECK (state IN ('preparing', 'ready')),
    created_by    TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    ready_at      TEXT
);
CREATE INDEX IF NOT EXISTS idx_crew_shared_documents_crew ON crew_shared_documents(crew_id, workspace_id);
CREATE INDEX IF NOT EXISTS idx_crew_shared_documents_workspace ON crew_shared_documents(workspace_id);
CREATE INDEX IF NOT EXISTS idx_crew_shared_documents_created_by ON crew_shared_documents(created_by);
CREATE INDEX IF NOT EXISTS idx_attachments_shared_crew ON attachments(shared_crew_id);
