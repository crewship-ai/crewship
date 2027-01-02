ALTER TABLE chat_run_audits ADD COLUMN strict_privacy INTEGER NOT NULL DEFAULT 0 CHECK (strict_privacy IN (0, 1));

CREATE TABLE chat_sheet_apply_audits (
    id TEXT NOT NULL PRIMARY KEY,
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    run_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    request_digest BLOB NOT NULL CHECK (length(request_digest) = 32),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'saved', 'refused', 'retryable')),
    reason TEXT,
    parts BLOB,
    receipt BLOB,
    CHECK (receipt IS NULL OR (state = 'saved' AND length(receipt) > 0 AND length(receipt) <= 65536)),
    CHECK (parts IS NULL OR (length(parts) > 0 AND length(parts) <= 16384)),
    UNIQUE (chat_id, run_id, request_id)
);

CREATE INDEX chat_sheet_apply_audits_run ON chat_sheet_apply_audits(chat_id, run_id, id);
