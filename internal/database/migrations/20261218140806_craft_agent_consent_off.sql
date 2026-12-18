-- craft_agent_consent_off: the person sent a message in a chat with a Craft
-- document open and "Allow agent edits" off, and no message document was
-- recorded for it (the send was queued, or its open_document claim did not
-- verify). It ends a carried consent for that document in that chat; it
-- binds nothing.
--
-- These markers lived in craft_agent_message_documents as message_id
-- 'off:<ref>'; 20261218003100 keys that table to conversation_messages, and
-- a marker names a queued item or an unverified send, not a stored message.
-- ref is the queue item or the message id, without a prefix. Rows go with
-- their chat and page.
CREATE TABLE IF NOT EXISTS craft_agent_consent_off (
    ref           TEXT NOT NULL CHECK (length(ref) BETWEEN 1 AND 128),
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    chat_id       TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    human_user_id TEXT NOT NULL,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (ref, workspace_id)
);
CREATE INDEX IF NOT EXISTS craft_agent_consent_off_chat ON craft_agent_consent_off(chat_id, workspace_id, page_id, created_at);
CREATE INDEX IF NOT EXISTS craft_agent_consent_off_page ON craft_agent_consent_off(page_id);
