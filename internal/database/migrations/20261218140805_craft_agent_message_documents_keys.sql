-- Keys for craft_agent_message_documents (20261218003000).
--
-- A row says which Craft document one person's chat message was about. It
-- must go with that message and that chat, as artifact_message_refs does:
-- deleting a chat (person, retention sweep) or a message (edit last message)
-- otherwise left rows naming deleted messages. Both exist when a row is
-- written (RecordCraftMessageDocument runs after the message is stored).
--
-- page_id must lead an index: pages are hard-deleted in normal use and the
-- cascade would scan the table under the write lock (TestForeignKeyIndexPolicy).
-- The chat index leads with chat_id for the chat cascade and still serves the
-- reads by (workspace_id, chat_id, page_id).
--
-- Rebuilt rather than altered (SQLite cannot add a foreign key). Rows whose
-- message or chat is already gone are not carried over.
CREATE TABLE craft_agent_message_documents_keyed (
    message_id    TEXT NOT NULL CHECK (length(message_id) BETWEEN 1 AND 128) REFERENCES conversation_messages(id) ON DELETE CASCADE,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    chat_id       TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    human_user_id TEXT NOT NULL,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    source        TEXT NOT NULL CHECK (source IN ('open_document', 'named')),
    version       INTEGER,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (message_id, workspace_id)
);
INSERT INTO craft_agent_message_documents_keyed(message_id,workspace_id,chat_id,human_user_id,page_id,source,version,created_at)
SELECT d.message_id,d.workspace_id,d.chat_id,d.human_user_id,d.page_id,d.source,d.version,d.created_at
FROM craft_agent_message_documents d
WHERE EXISTS (SELECT 1 FROM conversation_messages m WHERE m.id=d.message_id)
  AND EXISTS (SELECT 1 FROM chats c WHERE c.id=d.chat_id);
DROP TABLE craft_agent_message_documents;
ALTER TABLE craft_agent_message_documents_keyed RENAME TO craft_agent_message_documents;
CREATE INDEX IF NOT EXISTS craft_agent_message_documents_chat ON craft_agent_message_documents(chat_id, workspace_id, page_id, created_at);
CREATE INDEX IF NOT EXISTS craft_agent_message_documents_page ON craft_agent_message_documents(page_id);
