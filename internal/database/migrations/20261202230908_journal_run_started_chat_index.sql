-- Chat run state (internal/server/chat_run_state.go latestChatRun) looks up
-- the newest run.started entry of one chat on every history read and every
-- resume. The chat id is only in the payload, so without this index the
-- lookup filtered every run.started row in its time window with json_extract.
-- The expression and the predicate are the ones the query uses, verbatim, so
-- SQLite picks the partial index and reads only that chat's rows.
CREATE INDEX IF NOT EXISTS idx_journal_run_started_chat
    ON journal_entries(json_extract(payload, '$.chat_id'), ts)
    WHERE entry_type = 'run.started';
