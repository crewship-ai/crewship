-- A chat's file opened in its Craft application (owner decision 2026-12-16).
--
-- Clicking a file attached in a chat opens it in its Craft application as a
-- document that belongs to the chat: one Page per attachment, made by the
-- server from the stored file, owned by the person who started the chat and
-- kept out of the Artifacts library. "Share as artifact" sets shared_at, and
-- only then does the Page appear in the library like any other.
--
-- state: 'preparing' until version 1 is published from the stored bytes
-- (source_sha256 is the attachment's digest, checked when it is made), then
-- 'ready'. A 'preparing' row is taken over once it is stale.
CREATE TABLE IF NOT EXISTS chat_attachment_documents (
    page_id       TEXT NOT NULL PRIMARY KEY REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    chat_id       TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    attachment_id TEXT UNIQUE REFERENCES attachments(id) ON DELETE SET NULL,
    source_sha256 TEXT NOT NULL CHECK (length(source_sha256) = 64),
    -- The shape of a Craft application id (internal/craftapps), as the other
    -- Craft tables check it: the registry decides which applications exist.
    application   TEXT NOT NULL CHECK (application GLOB '[a-z]*craft' AND length(application) BETWEEN 6 AND 32 AND application NOT GLOB '*[^a-z0-9]*'),
    state         TEXT NOT NULL DEFAULT 'preparing' CHECK (state IN ('preparing', 'ready')),
    created_by    TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    ready_at      TEXT,
    shared_at     TEXT
);
CREATE INDEX IF NOT EXISTS idx_chat_attachment_documents_chat ON chat_attachment_documents(chat_id, workspace_id);
CREATE INDEX IF NOT EXISTS idx_chat_attachment_documents_workspace ON chat_attachment_documents(workspace_id);
CREATE INDEX IF NOT EXISTS idx_chat_attachment_documents_created_by ON chat_attachment_documents(created_by);
