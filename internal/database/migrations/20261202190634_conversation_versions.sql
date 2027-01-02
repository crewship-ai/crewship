-- Answer again / edit last message (chat v5, B1): a replaced message stays in
-- the append-only JSONL transcript, which records the replacement as a
-- supersede row. The searchable mirror carries the same mark so keyword
-- search and user modelling skip older versions.
ALTER TABLE conversation_messages ADD COLUMN superseded_at TEXT;
ALTER TABLE conversation_messages ADD COLUMN superseded_by TEXT NOT NULL DEFAULT '';

-- One answer per Idempotency-Key: a double click or a retry after a timeout
-- returns the stored answer and never starts a second run. Rows expire after
-- a day; the handler deletes expired rows when it writes.
CREATE TABLE chat_rerun_requests (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL CHECK (length(idempotency_key) BETWEEN 1 AND 128),
    request_hash TEXT NOT NULL,
    status_code INTEGER NOT NULL,
    response TEXT NOT NULL CHECK (length(response) <= 65536),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (user_id, chat_id, idempotency_key)
);
CREATE INDEX chat_rerun_requests_created_at ON chat_rerun_requests(created_at);

-- The latest summary of older messages composed into a chat run's context
-- (chat v5, B5). One row per chat, replaced by every run that summarised and
-- removed by a run that did not.
CREATE TABLE chat_context_summaries (
    chat_id TEXT PRIMARY KEY REFERENCES chats(id) ON DELETE CASCADE,
    run_id TEXT NOT NULL,
    summarized_messages INTEGER NOT NULL CHECK (summarized_messages >= 0),
    summary TEXT NOT NULL CHECK (length(summary) <= 1048576),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
