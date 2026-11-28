CREATE TABLE chat_sheet_apply_audits (
    id TEXT NOT NULL PRIMARY KEY,
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    run_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    request_digest BLOB NOT NULL CHECK (length(request_digest) = 32),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'saved', 'refused', 'retryable')),
    reason TEXT,
    parts BLOB,
    CHECK (parts IS NULL OR (length(parts) > 0 AND length(parts) <= 16384)),
    UNIQUE (chat_id, run_id, request_id, request_digest)
);

CREATE INDEX chat_sheet_apply_audits_run ON chat_sheet_apply_audits(chat_id, run_id, id);
