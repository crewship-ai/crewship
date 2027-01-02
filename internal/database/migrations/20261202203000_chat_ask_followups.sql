-- Chat v5 (B6 follow-up): the turn an answered ask_person question starts.
--
-- An agent that asked with ask_person ended its turn. When the person answers,
-- from the chat card or the Inbox, the answer must reach the agent as the next
-- user message ("<question> — <answer>") exactly once. One row per question
-- (escalation) is that guarantee: the first answer inserts it, a repeat finds
-- it. `pending` waits a short grace so the chat card, which sends the same
-- text itself, can deliver first; a send of that text marks it `delivered`.
-- Otherwise the server claims it (`pending` -> `queued`, one statement) and
-- puts the message in the chat's queue as the person who answered. Rows are
-- kept so a repeated answer never delivers twice.
CREATE TABLE chat_ask_followups (
    escalation_id TEXT PRIMARY KEY,
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    content TEXT NOT NULL CHECK (length(content) > 0 AND length(content) <= 262144),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'queued', 'delivered')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_chat_ask_followups_pending ON chat_ask_followups(state, created_at);
CREATE INDEX idx_chat_ask_followups_chat ON chat_ask_followups(chat_id, state);
