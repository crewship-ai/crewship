-- One App opened by a client without an account. The recipient is a lasting
-- person of one App; the link, the code and the sign-ins are credentials that
-- change on it, so answers and messages survive a new link. No table refers
-- to a workspace member as the client: a client is never a user.

-- What clients of an App see: a version with the approved fields, forms and
-- files. One row per App, the same for every recipient.
CREATE TABLE artifact_client_releases (
    page_id             TEXT NOT NULL PRIMARY KEY REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id        TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    release             INTEGER NOT NULL CHECK (release > 0),
    version             INTEGER NOT NULL CHECK (version > 0),
    view_json           TEXT NOT NULL CHECK (json_type(view_json) = 'object'),
    forms_json          TEXT NOT NULL CHECK (json_type(forms_json) = 'array'),
    files_json          TEXT NOT NULL CHECK (json_type(files_json) = 'array'),
    approved_by_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    approved_at         TEXT NOT NULL
);
CREATE INDEX idx_artifact_client_releases_workspace ON artifact_client_releases(workspace_id);

-- PDFs of the drawings a release shows, copied when it was approved. Clients
-- are given only these: what the server plots later does not change them. They
-- count against the artifact storage of the workspace; the expression is
-- storageLaterSourcesSQL's.
CREATE TABLE artifact_client_release_drawings (
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    release       INTEGER NOT NULL CHECK (release > 0),
    path          TEXT NOT NULL,
    sha256        TEXT NOT NULL CHECK (length(sha256) = 64),
    pages         INTEGER NOT NULL,
    missing_json  TEXT NOT NULL CHECK (json_type(missing_json) = 'object'),
    unchecked     INTEGER NOT NULL,
    content       BLOB NOT NULL CHECK (length(content) <= 8388608),
    PRIMARY KEY (page_id, path)
);
CREATE INDEX idx_artifact_client_release_drawings_workspace ON artifact_client_release_drawings(workspace_id);
CREATE TRIGGER artifact_client_release_drawings_storage_insert AFTER INSERT ON artifact_client_release_drawings BEGIN INSERT INTO artifact_storage_charge VALUES('i',NULL,NEW.workspace_id,0,coalesce(length(CAST(NEW.content AS BLOB)),0)+coalesce(length(CAST(NEW.path AS BLOB)),0)+128); END;
CREATE TRIGGER artifact_client_release_drawings_storage_delete AFTER DELETE ON artifact_client_release_drawings BEGIN INSERT INTO artifact_storage_charge VALUES('d',OLD.workspace_id,NULL,coalesce(length(CAST(OLD.content AS BLOB)),0)+coalesce(length(CAST(OLD.path AS BLOB)),0)+128,0); END;
CREATE TRIGGER artifact_client_release_drawings_storage_update AFTER UPDATE ON artifact_client_release_drawings BEGIN INSERT INTO artifact_storage_charge VALUES('u',OLD.workspace_id,NEW.workspace_id,coalesce(length(CAST(OLD.content AS BLOB)),0)+coalesce(length(CAST(OLD.path AS BLOB)),0)+128,coalesce(length(CAST(NEW.content AS BLOB)),0)+coalesce(length(CAST(NEW.path AS BLOB)),0)+128); END;

-- Tokens and codes are kept as hashes only. next_token_hash is a link the
-- recipient asked for by e-mail; it replaces token_hash when it is opened, so
-- a stranger who asks cannot end the link in use.
CREATE TABLE artifact_client_recipients (
    id                 TEXT NOT NULL PRIMARY KEY,
    workspace_id       TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id            TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    name               TEXT NOT NULL,
    email              TEXT NOT NULL CHECK (email = lower(email)),
    token_hash         TEXT UNIQUE,
    next_token_hash    TEXT UNIQUE,
    next_expires_at    TEXT,
    code_hash          TEXT,
    ttl_days           INTEGER NOT NULL CHECK (ttl_days BETWEEN 1 AND 365),
    expires_at         TEXT NOT NULL,
    revoked_at         TEXT,
    answers_closed_at  TEXT,
    issued_by_user_id  TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at         TEXT NOT NULL,
    link_issued_at     TEXT NOT NULL,
    last_seen_at       TEXT,
    UNIQUE (page_id, email)
);
CREATE INDEX idx_artifact_client_recipients_workspace ON artifact_client_recipients(workspace_id);
CREATE INDEX idx_artifact_client_recipients_email ON artifact_client_recipients(email);

CREATE TABLE artifact_client_sessions (
    token_hash    TEXT NOT NULL PRIMARY KEY,
    recipient_id  TEXT NOT NULL REFERENCES artifact_client_recipients(id) ON DELETE CASCADE,
    created_at    TEXT NOT NULL,
    expires_at    TEXT NOT NULL
);
CREATE INDEX idx_artifact_client_sessions_recipient ON artifact_client_sessions(recipient_id);

-- Answers of one respondent, a recipient or a member, to one form. revision
-- counts every save, so a second device cannot overwrite unseen changes.
-- sent_questions keeps the wording the answers belong to.
CREATE TABLE artifact_client_answers (
    id              TEXT NOT NULL PRIMARY KEY,
    workspace_id    TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id         TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    recipient_id    TEXT REFERENCES artifact_client_recipients(id) ON DELETE CASCADE,
    member_user_id  TEXT REFERENCES users(id) ON DELETE CASCADE,
    form_id         TEXT NOT NULL,
    revision        INTEGER NOT NULL CHECK (revision > 0),
    draft_json      TEXT,
    draft_saved_at  TEXT,
    sent_json       TEXT,
    sent_questions  TEXT,
    sent_version    INTEGER,
    sent_at         TEXT,
    sent_key        TEXT,
    CHECK ((recipient_id IS NULL) <> (member_user_id IS NULL)),
    CHECK ((sent_json IS NULL) = (sent_at IS NULL))
);
-- A recipient belongs to one App. recipient_id leads, for the delete of a client.
CREATE UNIQUE INDEX idx_artifact_client_answers_recipient ON artifact_client_answers(recipient_id, page_id, form_id) WHERE recipient_id IS NOT NULL;
CREATE UNIQUE INDEX idx_artifact_client_answers_member ON artifact_client_answers(page_id, member_user_id, form_id) WHERE member_user_id IS NOT NULL;
CREATE INDEX idx_artifact_client_answers_page ON artifact_client_answers(page_id);
CREATE INDEX idx_artifact_client_answers_workspace ON artifact_client_answers(workspace_id);

CREATE TABLE artifact_client_messages (
    id              TEXT NOT NULL PRIMARY KEY,
    workspace_id    TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id         TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    recipient_id    TEXT NOT NULL REFERENCES artifact_client_recipients(id) ON DELETE CASCADE,
    author_kind     TEXT NOT NULL CHECK (author_kind IN ('client', 'member')),
    author_user_id  TEXT REFERENCES users(id) ON DELETE SET NULL,
    body            TEXT NOT NULL,
    created_at      TEXT NOT NULL,
    CHECK (author_kind = 'member' OR author_user_id IS NULL)
);
CREATE INDEX idx_artifact_client_messages_recipient ON artifact_client_messages(recipient_id, created_at);
CREATE INDEX idx_artifact_client_messages_page ON artifact_client_messages(page_id);
CREATE INDEX idx_artifact_client_messages_workspace ON artifact_client_messages(workspace_id);

-- Clients whose data was erased, by ID only, so a restore of an older backup
-- does not bring them back. It belongs to this installation: it is not backed up
-- and refers to nothing that a restore replaces.
CREATE TABLE artifact_client_erasures (
    recipient_id  TEXT NOT NULL PRIMARY KEY,
    erased_at     TEXT NOT NULL
);

INSERT INTO feature_flags(id,key,description,enabled,created_at,updated_at)
 VALUES('ff_artifact_client_links','artifact_client_links','Client links: people without an account open one App and answer its forms',0,datetime('now'),datetime('now'))
 ON CONFLICT(key) DO NOTHING;
