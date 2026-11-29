-- Explicit artifact consent and its accepted transcript record commit together.
CREATE TABLE conversation_artifact_turns (
    message_id TEXT PRIMARY KEY REFERENCES conversation_messages(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    session_id TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    fingerprint TEXT NOT NULL CHECK (length(fingerprint) = 64),
    timestamp TEXT NOT NULL,
    payload BLOB NOT NULL
);

CREATE INDEX conversation_artifact_turns_session
    ON conversation_artifact_turns(session_id, timestamp, message_id);
