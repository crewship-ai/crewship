-- Chat v5 "Remember from this chat": what a person saved to memory from one
-- chat's suggestion card, in one request.
--
-- One row per save. The client's operation id (the proposal id the agent's
-- propose_memory call returned) makes a retried save answer with the first
-- result instead of writing twice. `items` lists exactly what was written
-- ([{destination, entry, ...}]) so Undo removes those entries and nothing
-- else. `pending` is a save whose writes are under way; a retry of it resumes
-- with the same per-entry operation ids, which the memory writes answer
-- idempotently. The newest `saved` row of a chat is the "Since last memory
-- update" marker.
--
-- user_id leads the unique key, so its users FK is indexed; chat_id leads the
-- second index, so a deleted chat takes its rows without a scan.
CREATE TABLE IF NOT EXISTS chat_memory_saves (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    chat_id      TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    agent_id     TEXT NOT NULL,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    operation_id TEXT NOT NULL CHECK (length(operation_id) > 0 AND length(operation_id) <= 64),
    state        TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'saved', 'undone')),
    items        TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(items) AND length(items) <= 65536),
    created_at   TEXT NOT NULL,
    saved_at     TEXT,
    undone_at    TEXT,
    UNIQUE (user_id, chat_id, operation_id)
);
CREATE INDEX IF NOT EXISTS idx_chat_memory_saves_chat ON chat_memory_saves(chat_id, state, saved_at);
