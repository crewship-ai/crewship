-- What clients of an App see of an entry while the team has another form of it:
-- the form its owner approved last. It exists only for an entry with
-- awaits_show = 1 that clients have seen. The entry itself and its photos are
-- the team's.
CREATE TABLE artifact_entry_approved (
    workspace_id  TEXT NOT NULL,
    page_id       TEXT NOT NULL,
    collection    TEXT NOT NULL,
    document_id   TEXT NOT NULL,
    value_json    TEXT NOT NULL CHECK (json_valid(value_json) AND json_type(value_json) = 'object'),
    -- An agent wrote it; no name is kept.
    by_agent      INTEGER NOT NULL CHECK (by_agent IN (0, 1)),
    PRIMARY KEY (workspace_id, page_id, collection, document_id),
    FOREIGN KEY (workspace_id, page_id, collection, document_id) REFERENCES artifact_data_documents(workspace_id, page_id, collection, id) ON DELETE CASCADE
);
CREATE TABLE artifact_entry_approved_photos (
    workspace_id  TEXT NOT NULL,
    page_id       TEXT NOT NULL,
    collection    TEXT NOT NULL,
    document_id   TEXT NOT NULL,
    position      INTEGER NOT NULL CHECK (position >= 0),
    sha256        TEXT NOT NULL,
    width         INTEGER NOT NULL CHECK (width > 0),
    height        INTEGER NOT NULL CHECK (height > 0),
    small_sha256  TEXT NOT NULL,
    small_width   INTEGER NOT NULL CHECK (small_width > 0),
    small_height  INTEGER NOT NULL CHECK (small_height > 0),
    media_type    TEXT NOT NULL CHECK (media_type IN ('image/jpeg', 'image/png')),
    alt           TEXT NOT NULL DEFAULT '' CHECK (length(alt) <= 300),
    PRIMARY KEY (workspace_id, page_id, collection, document_id, position),
    FOREIGN KEY (workspace_id, page_id, collection, document_id) REFERENCES artifact_entry_approved(workspace_id, page_id, collection, document_id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, page_id, sha256) REFERENCES artifact_file_blobs(workspace_id, page_id, sha256),
    FOREIGN KEY (workspace_id, page_id, small_sha256) REFERENCES artifact_file_blobs(workspace_id, page_id, sha256)
);
CREATE INDEX idx_artifact_entry_approved_photos_digest ON artifact_entry_approved_photos(sha256, workspace_id, page_id);
CREATE INDEX idx_artifact_entry_approved_photos_small ON artifact_entry_approved_photos(small_sha256, workspace_id, page_id);

-- An entry that is shown as the team has it, or hidden, has no other form.
CREATE TRIGGER artifact_entry_approved_ends AFTER UPDATE OF awaits_show, client_state ON artifact_data_documents WHEN NEW.awaits_show = 0 OR NEW.client_state = 'hidden'
BEGIN
 DELETE FROM artifact_entry_approved WHERE workspace_id = NEW.workspace_id AND page_id = NEW.page_id AND collection = NEW.collection AND document_id = NEW.id;
END;

-- The owner hid all data of a chart, and what is added to it stays hidden too.
ALTER TABLE artifact_data_collections ADD COLUMN hidden_from_clients INTEGER NOT NULL DEFAULT 0 CHECK (hidden_from_clients IN (0, 1));
-- Its data waited as a whole when the owner approved another version. It goes on
-- as a whole while any of it waits, however that version shows it.
ALTER TABLE artifact_data_collections ADD COLUMN waits_as_whole INTEGER NOT NULL DEFAULT 0 CHECK (waits_as_whole IN (0, 1));

-- Everything clients see of an App's data, for every way they read it: an entry
-- as it is, or while a change of it waits its approved form.
CREATE VIEW artifact_client_documents AS
 SELECT d.workspace_id, d.page_id, d.collection, d.id, d.value_json, d.updated_by LIKE 'agent:%' AS by_agent FROM artifact_data_documents d
  WHERE d.awaits_show = 0 AND NOT EXISTS (SELECT 1 FROM artifact_data_collections c WHERE c.workspace_id = d.workspace_id AND c.page_id = d.page_id AND c.name = d.collection AND c.hidden_from_clients)
 UNION ALL SELECT a.workspace_id, a.page_id, a.collection, a.document_id, a.value_json, a.by_agent
  FROM artifact_entry_approved a JOIN artifact_data_documents d ON d.workspace_id = a.workspace_id AND d.page_id = a.page_id AND d.collection = a.collection AND d.id = a.document_id
  WHERE d.client_state = 'pending' AND NOT EXISTS (SELECT 1 FROM artifact_data_collections c WHERE c.workspace_id = d.workspace_id AND c.page_id = d.page_id AND c.name = d.collection AND c.hidden_from_clients);
CREATE VIEW artifact_client_photos AS
 SELECT p.workspace_id, p.page_id, p.collection, p.document_id, p.position, p.sha256, p.width, p.height, p.small_sha256, p.small_width, p.small_height, p.media_type, p.alt
  FROM artifact_entry_photos p JOIN artifact_data_documents d ON d.workspace_id = p.workspace_id AND d.page_id = p.page_id AND d.collection = p.collection AND d.id = p.document_id
  WHERE d.awaits_show = 0 AND NOT EXISTS (SELECT 1 FROM artifact_data_collections c WHERE c.workspace_id = d.workspace_id AND c.page_id = d.page_id AND c.name = d.collection AND c.hidden_from_clients)
 UNION ALL SELECT p.workspace_id, p.page_id, p.collection, p.document_id, p.position, p.sha256, p.width, p.height, p.small_sha256, p.small_width, p.small_height, p.media_type, p.alt
  FROM artifact_entry_approved_photos p JOIN artifact_data_documents d ON d.workspace_id = p.workspace_id AND d.page_id = p.page_id AND d.collection = p.collection AND d.id = p.document_id
  WHERE d.client_state = 'pending' AND NOT EXISTS (SELECT 1 FROM artifact_data_collections c WHERE c.workspace_id = d.workspace_id AND c.page_id = d.page_id AND c.name = d.collection AND c.hidden_from_clients);

-- The bytes of a photo are given up when nothing here names them any more.
CREATE VIEW artifact_file_uses AS
 SELECT workspace_id, page_id, sha256 FROM artifact_version_files
 UNION ALL SELECT workspace_id, page_id, sha256 FROM artifact_entry_photos
 UNION ALL SELECT workspace_id, page_id, small_sha256 FROM artifact_entry_photos
 UNION ALL SELECT workspace_id, page_id, sha256 FROM artifact_entry_proposals
 UNION ALL SELECT workspace_id, page_id, small_sha256 FROM artifact_entry_proposals
 UNION ALL SELECT workspace_id, page_id, sha256 FROM artifact_entry_approved_photos
 UNION ALL SELECT workspace_id, page_id, small_sha256 FROM artifact_entry_approved_photos;
DROP TRIGGER artifact_entry_photo_gone;
CREATE TRIGGER artifact_entry_photo_gone AFTER DELETE ON artifact_entry_photos
BEGIN
 DELETE FROM artifact_file_blobs WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND sha256 IN (OLD.sha256, OLD.small_sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_file_uses u WHERE u.workspace_id = OLD.workspace_id AND u.page_id = OLD.page_id AND u.sha256 = artifact_file_blobs.sha256);
END;
DROP TRIGGER artifact_entry_proposal_gone;
CREATE TRIGGER artifact_entry_proposal_gone AFTER DELETE ON artifact_entry_proposals WHEN OLD.kind = 'photo'
BEGIN
 DELETE FROM artifact_file_blobs WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND sha256 IN (OLD.sha256, OLD.small_sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_file_uses u WHERE u.workspace_id = OLD.workspace_id AND u.page_id = OLD.page_id AND u.sha256 = artifact_file_blobs.sha256);
END;
CREATE TRIGGER artifact_entry_approved_photo_gone AFTER DELETE ON artifact_entry_approved_photos
BEGIN
 DELETE FROM artifact_file_blobs WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND sha256 IN (OLD.sha256, OLD.small_sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_file_uses u WHERE u.workspace_id = OLD.workspace_id AND u.page_id = OLD.page_id AND u.sha256 = artifact_file_blobs.sha256);
END;

CREATE TRIGGER artifact_entry_approved_storage_insert AFTER INSERT ON artifact_entry_approved BEGIN INSERT INTO artifact_storage_charge VALUES('i',NULL,NEW.workspace_id,0,coalesce(length(CAST(NEW.value_json AS BLOB)),0)+256); END;
CREATE TRIGGER artifact_entry_approved_storage_update AFTER UPDATE OF value_json ON artifact_entry_approved BEGIN INSERT INTO artifact_storage_charge VALUES('u',OLD.workspace_id,NEW.workspace_id,coalesce(length(CAST(OLD.value_json AS BLOB)),0)+256,coalesce(length(CAST(NEW.value_json AS BLOB)),0)+256); END;
CREATE TRIGGER artifact_entry_approved_storage_delete AFTER DELETE ON artifact_entry_approved BEGIN INSERT INTO artifact_storage_charge VALUES('d',OLD.workspace_id,NULL,coalesce(length(CAST(OLD.value_json AS BLOB)),0)+256,0); END;
