-- The first version of idx_journal_run_started_chat (migration
-- 20261202230908) indexed json_extract(payload, '$.chat_id') for every
-- run.started row, so inserting a run.started entry with a non-JSON payload
-- failed with "malformed JSON". That migration is now a no-op and this one
-- creates the guarded index; a database that applied the earlier text has the
-- unguarded one, so it is dropped first. A database that applied an
-- intermediate text with the guard gets the same index back.
DROP INDEX IF EXISTS idx_journal_run_started_chat;
CREATE INDEX IF NOT EXISTS idx_journal_run_started_chat
    ON journal_entries(json_extract(payload, '$.chat_id'), ts)
    WHERE entry_type = 'run.started' AND json_valid(payload);
