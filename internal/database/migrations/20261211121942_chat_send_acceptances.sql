-- Safe retry of a chat send (Chat v5 serial mailbox, handoff §5.2).
--
-- chat_send_acceptances remembers, per chat and sender, every
-- client_message_id the server accepted. A client that lost the answer to a
-- send and sends the same message again with the same id is told the send was
-- already accepted (the queue item and/or the saved message), and nothing
-- runs a second time. The record outlives the queue row: it stays when the
-- item is claimed, run, saved as a transcript message or removed, and across
-- a restart. It is kept for seven days (chat start retention pass).
--
-- state:
--   pending  - a send holds the id while it is being admitted. Only that send
--              may turn it into accepted; a refusal that saved nothing
--              deletes the row, and so does the next boot (no admission
--              survives a restart). reservation names the send.
--   accepted - the send was queued (queued_item_id) or its human turn is
--              being saved (message_id). A queued item gets its message_id
--              when it is saved; one removed before it ran keeps
--              queued_item_id and no message_id.
--
-- The primary key is the uniqueness rule: one acceptance per chat, sender and
-- id. The same id from another sender, or in another chat, is another send.
-- user_id has no foreign key on purpose: users are only soft-deleted, and an
-- erasure deletes the subject's rows itself (admin GDPR erase).
CREATE TABLE chat_send_acceptances (
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL,
    client_message_id TEXT NOT NULL CHECK (length(client_message_id) BETWEEN 1 AND 128),
    state TEXT NOT NULL CHECK (state IN ('pending', 'accepted')),
    reservation TEXT NOT NULL DEFAULT '',
    queued_item_id TEXT,
    message_id TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (chat_id, user_id, client_message_id)
);

CREATE INDEX idx_chat_send_acceptances_reservation
    ON chat_send_acceptances(reservation)
    WHERE reservation <> '';

CREATE INDEX idx_chat_send_acceptances_queued_item
    ON chat_send_acceptances(queued_item_id)
    WHERE queued_item_id IS NOT NULL;

CREATE INDEX idx_chat_send_acceptances_created
    ON chat_send_acceptances(created_at);

-- The queue's own client id index was unique per chat, so two people who
-- happened to use the same id in one chat refused each other. It is unique
-- per chat and sender now, like the acceptance record.
DROP INDEX idx_chat_queued_messages_client_message;
CREATE UNIQUE INDEX idx_chat_queued_messages_client_message
    ON chat_queued_messages(chat_id, user_id, client_message_id)
    WHERE client_message_id IS NOT NULL;
