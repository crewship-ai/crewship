-- One row for each browser that has signed in here, so that of several sign-ins
-- sent at the same time only one opens a session.
--
-- slot_hash is the SHA-256 of a random secret the browser keeps for this
-- address. n counts its sign-ins: each one names the number it starts from and
-- moves it by one. attempt_hash is the SHA-256 of that sign-in's own random
-- secret, which withdraws it. session_id is the session the last one opened. It has no
-- foreign key: the number has to outlive the session.
CREATE TABLE browser_sign_ins (
    slot_hash    TEXT PRIMARY KEY,
    n            INTEGER NOT NULL CHECK (n > 0),
    attempt_hash TEXT NOT NULL,
    session_id   TEXT NOT NULL,
    updated_at   TEXT NOT NULL
);
CREATE INDEX idx_browser_sign_ins_updated ON browser_sign_ins(updated_at);
