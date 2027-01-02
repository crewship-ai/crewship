-- What an agent proposes for an entry of an App and its owner has not decided
-- about. It is kept apart from the App's data, so whatever reads the data does
-- not see it. One row is one decision: the text of an entry, or one photo. It
-- is never changed: other words or another description are another row, and
-- the ID an owner decided about names exactly what they saw.
CREATE TABLE artifact_entry_proposals (
    id            TEXT NOT NULL PRIMARY KEY,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    collection    TEXT NOT NULL,
    document_id   TEXT NOT NULL,
    kind          TEXT NOT NULL CHECK (kind IN ('text', 'photo')),
    -- The version the agent knows its entry by while this waits.
    version       INTEGER NOT NULL CHECK (version > 0),
    -- The text, or for a photo the entry it makes when there is none yet: only the day.
    value_json    TEXT NOT NULL CHECK (json_valid(value_json) AND json_type(value_json) = 'object'),
    -- The digest of the text it takes the place of; NULL when there was no entry.
    base_sha256   TEXT,
    sha256        TEXT,
    width         INTEGER NOT NULL DEFAULT 0,
    height        INTEGER NOT NULL DEFAULT 0,
    small_sha256  TEXT,
    small_width   INTEGER NOT NULL DEFAULT 0,
    small_height  INTEGER NOT NULL DEFAULT 0,
    media_type    TEXT,
    alt           TEXT NOT NULL DEFAULT '' CHECK (length(alt) <= 300),
    -- The run, its chat and the person whose message started it. Only that
    -- person, the agent in that chat and the owner of the App read this.
    agent_id      TEXT REFERENCES agents(id) ON DELETE SET NULL,
    run_id        TEXT NOT NULL,
    chat_id       TEXT REFERENCES chats(id) ON DELETE SET NULL,
    human_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    proposed_at   TEXT NOT NULL,
    CHECK (CASE kind WHEN 'text' THEN sha256 IS NULL AND small_sha256 IS NULL AND media_type IS NULL
      ELSE base_sha256 IS NULL AND sha256 IS NOT NULL AND small_sha256 IS NOT NULL AND media_type IS NOT NULL AND media_type IN ('image/jpeg', 'image/png')
       AND width > 0 AND height > 0 AND small_width > 0 AND small_height > 0 END),
    FOREIGN KEY (workspace_id, page_id, sha256) REFERENCES artifact_file_blobs(workspace_id, page_id, sha256),
    FOREIGN KEY (workspace_id, page_id, small_sha256) REFERENCES artifact_file_blobs(workspace_id, page_id, sha256)
);
CREATE UNIQUE INDEX idx_artifact_entry_proposals_text ON artifact_entry_proposals(page_id, collection, document_id) WHERE kind = 'text';
CREATE INDEX idx_artifact_entry_proposals_entry ON artifact_entry_proposals(workspace_id, page_id, collection, document_id);
CREATE INDEX idx_artifact_entry_proposals_digest ON artifact_entry_proposals(sha256, workspace_id, page_id);
CREATE INDEX idx_artifact_entry_proposals_small ON artifact_entry_proposals(small_sha256, workspace_id, page_id);
CREATE INDEX idx_artifact_entry_proposals_agent ON artifact_entry_proposals(agent_id);
CREATE INDEX idx_artifact_entry_proposals_chat ON artifact_entry_proposals(chat_id);
CREATE INDEX idx_artifact_entry_proposals_human ON artifact_entry_proposals(human_user_id);

CREATE TRIGGER artifact_entry_proposal_fixed BEFORE UPDATE OF id, workspace_id, page_id, collection, document_id, kind, version, value_json, sha256, width, height, small_sha256, small_width, small_height, media_type, alt, run_id, proposed_at ON artifact_entry_proposals
BEGIN
 SELECT RAISE(ABORT, 'a proposal is replaced, not changed');
END;

-- Why clients do not see an entry with awaits_show = 1: the team has it and
-- they do not yet, or the owner hid it. It is empty for entries from before
-- this, where the two cannot be told apart.
ALTER TABLE artifact_data_documents ADD COLUMN client_state TEXT CHECK (client_state IS NULL OR client_state IN ('pending', 'hidden') AND awaits_show = 1);

-- An entry that comes again after it was deleted goes on from this version, so
-- that a decision about the earlier one does not fit it. What was proposed for
-- the deleted entry goes with it.
ALTER TABLE artifact_data_collections ADD COLUMN version_floor INTEGER NOT NULL DEFAULT 0 CHECK (version_floor >= 0);
CREATE TRIGGER artifact_data_document_gone AFTER DELETE ON artifact_data_documents
BEGIN
 UPDATE artifact_data_collections SET version_floor = max(version_floor, OLD.version) WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND name = OLD.collection;
 DELETE FROM artifact_entry_proposals WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND collection = OLD.collection AND document_id = OLD.id;
END;

-- The bytes of a photo are given up when no version, entry or proposal of the
-- App has them any more.
DROP TRIGGER artifact_entry_photo_gone;
CREATE TRIGGER artifact_entry_photo_gone AFTER DELETE ON artifact_entry_photos
BEGIN
 DELETE FROM artifact_file_blobs WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND sha256 IN (OLD.sha256, OLD.small_sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_version_files f WHERE f.workspace_id = OLD.workspace_id AND f.page_id = OLD.page_id AND f.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_photos p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_photos p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.small_sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_proposals p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_proposals p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.small_sha256 = artifact_file_blobs.sha256);
END;
CREATE TRIGGER artifact_entry_proposal_gone AFTER DELETE ON artifact_entry_proposals WHEN OLD.kind = 'photo'
BEGIN
 DELETE FROM artifact_file_blobs WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND sha256 IN (OLD.sha256, OLD.small_sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_version_files f WHERE f.workspace_id = OLD.workspace_id AND f.page_id = OLD.page_id AND f.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_photos p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_photos p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.small_sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_proposals p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_proposals p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.small_sha256 = artifact_file_blobs.sha256);
END;

CREATE TRIGGER artifact_entry_proposals_storage_insert AFTER INSERT ON artifact_entry_proposals BEGIN INSERT INTO artifact_storage_charge VALUES('i',NULL,NEW.workspace_id,0,coalesce(length(CAST(NEW.value_json AS BLOB)),0)+coalesce(length(CAST(NEW.alt AS BLOB)),0)+512); END;
CREATE TRIGGER artifact_entry_proposals_storage_delete AFTER DELETE ON artifact_entry_proposals BEGIN INSERT INTO artifact_storage_charge VALUES('d',OLD.workspace_id,NULL,coalesce(length(CAST(OLD.value_json AS BLOB)),0)+coalesce(length(CAST(OLD.alt AS BLOB)),0)+512,0); END;
