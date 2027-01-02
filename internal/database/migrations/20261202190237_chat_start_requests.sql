-- The first send of a new agent chat (PRD chat v5, B10) is one idempotent
-- step keyed by the client's request id: the first request with a key creates
-- the chat, every later request with it continues that chat, and the message
-- id is recorded so a repeat answers it instead of sending again.
-- Deleting the chat deletes its key, so a later retry starts over.
CREATE TABLE IF NOT EXISTS chat_start_requests (
    workspace_id      TEXT NOT NULL,
    user_id           TEXT NOT NULL,
    client_request_id TEXT NOT NULL,
    agent_id          TEXT NOT NULL,
    chat_id           TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    message_id        TEXT,
    created_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (workspace_id, user_id, client_request_id)
);
CREATE INDEX IF NOT EXISTS idx_chat_start_requests_chat ON chat_start_requests(chat_id);
