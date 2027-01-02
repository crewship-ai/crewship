-- Chat v5 serial mailbox (study STUDY-AGENT-FORK-PARALLELISM §6.2, T-F01).
--
-- chat_queued_messages.agent_id is set while an item waits for its agent to
-- finish work in another chat or run (the mailbox). The agent's next release
-- starts exactly one waiting item: the one queued first across all of that
-- agent's chats. The column is durable, so a restart keeps these items
-- queued and the server starts them on its own once the agent is free,
-- instead of pausing them for "Send now". Empty means the item waits only
-- for a run in its own chat (B4), which a restart pauses as before.
--
-- chat_queued_messages.client_message_id is the sender's own id for the
-- message. Enqueueing the same id in the same chat again returns the item
-- already queued, so a client that resends after a lost acknowledgement
-- does not queue the message twice. NULL means the sender gave none.
ALTER TABLE chat_queued_messages ADD COLUMN agent_id TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_queued_messages ADD COLUMN client_message_id TEXT;

CREATE UNIQUE INDEX idx_chat_queued_messages_client_message
    ON chat_queued_messages(chat_id, client_message_id)
    WHERE client_message_id IS NOT NULL;

CREATE INDEX idx_chat_queued_messages_agent_wait
    ON chat_queued_messages(agent_id, state, created_at)
    WHERE agent_id <> '';
