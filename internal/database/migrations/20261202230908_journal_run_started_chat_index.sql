-- Chat run state (internal/server/chat_run_state.go latestChatRun) looks up
-- the newest run.started entry of one chat on every history read and every
-- resume; idx_journal_run_started_chat serves it.
--
-- This version first created that index, without the json_valid(payload)
-- guard. Migration 20261202235342 creates the guarded index, and replaces the
-- unguarded one on a database that applied the earlier text. This file is
-- now a no-op so an upgrade builds the index on journal_entries once, not
-- twice; the final schema is the same.
SELECT 1;
