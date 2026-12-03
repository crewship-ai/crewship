-- Chat v5 (B4, B9): messages waiting for their turn in a chat.
--
-- chat_queued_messages holds messages a person sent while the agent was still
-- answering in the same chat. When the run ends the next `queued` row starts
-- automatically; a Stop or a failed run turns every `queued` row into
-- `paused`, which only "Send now" starts again. `starting` marks the row the
-- server has claimed and is handing to the normal send path; the row is
-- deleted once that send saved the message to the transcript. After a server
-- restart every row is set to `paused`, so a restart never runs anything on
-- its own. Each row keeps its author: in a group chat the queued turn runs as
-- the person who wrote it.
CREATE TABLE chat_queued_messages (
    id TEXT PRIMARY KEY,
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    content TEXT NOT NULL CHECK (length(content) > 0 AND length(content) <= 262144),
    attachments TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(attachments)),
    max_turns INTEGER NOT NULL DEFAULT 0 CHECK (max_turns >= 0),
    position INTEGER NOT NULL,
    state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'paused', 'starting')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_chat_queued_messages_chat ON chat_queued_messages(chat_id, position);

-- chat_credential_waits marks a saved message that did not run because the
-- agent had no model credential. When a credential that pays for the agent's
-- model appears, the message runs once (the row is claimed `waiting` ->
-- `starting` in one statement) and the row is deleted.
CREATE TABLE chat_credential_waits (
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    message_id TEXT NOT NULL,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    agent_id TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'starting')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (chat_id, message_id)
);

CREATE INDEX idx_chat_credential_waits_state ON chat_credential_waits(state, created_at);
