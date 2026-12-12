-- A first send whose agent was busy elsewhere can be accepted into the new
-- chat's queue instead of running (Chat v5 serial mailbox, queue_if_busy).
-- Nothing is saved yet, so the key records the queue item instead of a
-- message id: a retry with the same key answers "queued" and never queues the
-- message a second time. NULL for every key whose message was sent.
ALTER TABLE chat_start_requests ADD COLUMN queued_item_id TEXT;
