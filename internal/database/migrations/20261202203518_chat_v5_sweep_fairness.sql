-- Chat v5 background passes must make progress past rows they cannot finish.
--
-- chat_credential_waits.checked_at: when the credential sweep last looked at
-- a wait and found its agent still without a credential. The sweep reads the
-- least recently checked waits first, so waits that never get a credential
-- cannot hide newer ones. Empty means never checked.
ALTER TABLE chat_credential_waits ADD COLUMN checked_at TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_chat_credential_waits_checked ON chat_credential_waits(state, checked_at, created_at);

-- chat_ask_followups.attempts / next_attempt_at: a follow-up that could not
-- be put in the chat's queue stays pending and is retried with backoff.
ALTER TABLE chat_ask_followups ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat_ask_followups ADD COLUMN next_attempt_at TEXT NOT NULL DEFAULT '';

-- chat_start_requests.retention_skipped_at: the retention pass could not
-- delete this abandoned chat (it is in use). The pass reads never-skipped and
-- least recently skipped rows first, so one refused chat does not pin the
-- batch window.
ALTER TABLE chat_start_requests ADD COLUMN retention_skipped_at TEXT;
