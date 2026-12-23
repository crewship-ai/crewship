-- A file shared with the crew opens in whichever Craft application reads it
-- (PDF, CAD, FigCraft and presentations too), as a chat's own file does
-- (20261218140809). The registry decides which applications exist; the table
-- only checks the shape of the id. Rebuilt: SQLite cannot change a CHECK.
CREATE TABLE crew_shared_documents_every_app (
    page_id       TEXT NOT NULL PRIMARY KEY REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    crew_id       TEXT NOT NULL REFERENCES crews(id) ON DELETE CASCADE,
    attachment_id TEXT UNIQUE REFERENCES attachments(id) ON DELETE SET NULL,
    source_sha256 TEXT NOT NULL CHECK (length(source_sha256) = 64),
    application   TEXT NOT NULL CHECK (application GLOB '[a-z]*craft' AND length(application) BETWEEN 6 AND 32 AND application NOT GLOB '*[^a-z0-9]*'),
    state         TEXT NOT NULL DEFAULT 'preparing' CHECK (state IN ('preparing', 'ready')),
    created_by    TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    ready_at      TEXT
);
INSERT INTO crew_shared_documents_every_app(page_id,workspace_id,crew_id,attachment_id,source_sha256,application,state,created_by,created_at,ready_at)
SELECT page_id,workspace_id,crew_id,attachment_id,source_sha256,application,state,created_by,created_at,ready_at FROM crew_shared_documents;
DROP TABLE crew_shared_documents;
ALTER TABLE crew_shared_documents_every_app RENAME TO crew_shared_documents;
CREATE INDEX IF NOT EXISTS idx_crew_shared_documents_crew ON crew_shared_documents(crew_id, workspace_id);
CREATE INDEX IF NOT EXISTS idx_crew_shared_documents_workspace ON crew_shared_documents(workspace_id);
CREATE INDEX IF NOT EXISTS idx_crew_shared_documents_created_by ON crew_shared_documents(created_by);
