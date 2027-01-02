CREATE TABLE crew_network_request_feedback (
    request_id TEXT NOT NULL REFERENCES crew_network_requests(id) ON DELETE CASCADE,
    chat_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    reason TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (request_id,chat_id,user_id)
);
