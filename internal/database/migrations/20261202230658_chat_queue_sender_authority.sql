-- Chat v5: the sender's authority travels with work the server runs later.
--
-- A queued message, a credential wait and an answered ask_person follow-up
-- run later as their author. `authority` holds the author's chat authority
-- receipt (chataudience.Receipt as JSON) captured when the message was sent
-- or the question answered; the later run resumes fenced on it, exactly like
-- a deferred provisioning resume, so a revoked session or token, a removed
-- member or a changed chat audience refuses the run instead of resolving the
-- author's authority afresh. Empty means none was captured: such a row never
-- runs on its own.
--
-- chat_queued_messages.not_run_reason says why a paused item did not start
-- ("authority_revoked", "authority_required", "author_busy"), so the queue
-- shows it. "Send now" by the author clears it with fresh authority.
ALTER TABLE chat_queued_messages ADD COLUMN authority TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_queued_messages ADD COLUMN not_run_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_credential_waits ADD COLUMN authority TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_ask_followups ADD COLUMN authority TEXT NOT NULL DEFAULT '';
