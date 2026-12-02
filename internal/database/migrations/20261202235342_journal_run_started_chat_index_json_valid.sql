-- The first version of idx_journal_run_started_chat (migration
-- 20261202230908) indexed json_extract(payload, '$.chat_id') for every
-- run.started row, so inserting a run.started entry with a non-JSON payload
-- failed with "malformed JSON". That migration now creates the guarded index;
-- a database that applied the earlier text still has the unguarded one, so it
-- is replaced here. On a database that already has the guarded index this
-- recreates the same index.
DROP INDEX IF EXISTS idx_journal_run_started_chat;
CREATE INDEX IF NOT EXISTS idx_journal_run_started_chat
    ON journal_entries(json_extract(payload, '$.chat_id'), ts)
    WHERE entry_type = 'run.started' AND json_valid(payload);
