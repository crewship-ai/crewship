-- Photos of one entry of an App's data, such as a day in a diary. They are
-- kept beside the entry's values: nothing a person or an agent writes into the
-- values can name a photo, and adding one needs no new version of the App.
--
-- Only cleaned copies are stored (internal/photo); the file they were made of
-- never is. The bytes live in the attachment tree like those of attached files,
-- and artifact_file_blobs keeps them on disk, in backups and in the limits.
--
-- source_sha256 is the digest of the file a person sent, so that sending it
-- again adds nothing. It is NULL for a photo an agent added.
CREATE TABLE artifact_entry_photos (
    workspace_id     TEXT NOT NULL,
    page_id          TEXT NOT NULL,
    collection       TEXT NOT NULL,
    document_id      TEXT NOT NULL,
    position         INTEGER NOT NULL CHECK (position >= 0),
    sha256           TEXT NOT NULL,
    width            INTEGER NOT NULL CHECK (width > 0),
    height           INTEGER NOT NULL CHECK (height > 0),
    small_sha256     TEXT NOT NULL,
    small_width      INTEGER NOT NULL CHECK (small_width > 0),
    small_height     INTEGER NOT NULL CHECK (small_height > 0),
    media_type       TEXT NOT NULL CHECK (media_type IN ('image/jpeg', 'image/png')),
    alt              TEXT NOT NULL DEFAULT '' CHECK (length(alt) <= 300),
    added_by         TEXT NOT NULL,
    added_at         TEXT NOT NULL,
    source_sha256    TEXT,
    PRIMARY KEY (workspace_id, page_id, collection, document_id, position),
    FOREIGN KEY (workspace_id, page_id, collection, document_id) REFERENCES artifact_data_documents(workspace_id, page_id, collection, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, page_id, sha256) REFERENCES artifact_file_blobs(workspace_id, page_id, sha256),
    FOREIGN KEY (workspace_id, page_id, small_sha256) REFERENCES artifact_file_blobs(workspace_id, page_id, sha256)
);
CREATE INDEX idx_artifact_entry_photos_digest ON artifact_entry_photos(sha256, workspace_id, page_id);
CREATE INDEX idx_artifact_entry_photos_small ON artifact_entry_photos(small_sha256, workspace_id, page_id);

-- The team sees an entry at once, clients of the App only when its owner shows
-- it. That is kept with the entry, not with its photos: an entry that once had
-- photos goes on waiting when the last of them is taken away. An entry waits
-- after every change its owner did not make. One that never had photos has
-- neither value and is not held back. shown_by_user_id is who decided, so that
-- a later way to show at once can leave it empty.
ALTER TABLE artifact_data_documents ADD COLUMN awaits_show INTEGER NOT NULL DEFAULT 0 CHECK (awaits_show IN (0, 1));
ALTER TABLE artifact_data_documents ADD COLUMN shown_at TEXT CHECK (shown_at IS NULL OR awaits_show = 0);
ALTER TABLE artifact_data_documents ADD COLUMN shown_by_user_id TEXT REFERENCES users(id) ON DELETE SET NULL CHECK (shown_by_user_id IS NULL OR shown_at IS NOT NULL);
CREATE INDEX idx_artifact_data_documents_shown_by ON artifact_data_documents(shown_by_user_id) WHERE shown_by_user_id IS NOT NULL;

-- What was shown is what stays. added_by and source_sha256 change only to
-- forget a person.
CREATE TRIGGER artifact_entry_photo_fixed BEFORE UPDATE OF workspace_id, page_id, collection, document_id, position, sha256, width, height, small_sha256, small_width, small_height, media_type, alt, added_by, added_at, source_sha256 ON artifact_entry_photos
WHEN NEW.added_by IS NOT 'erased' OR NEW.source_sha256 IS NOT NULL OR NEW.workspace_id IS NOT OLD.workspace_id OR NEW.page_id IS NOT OLD.page_id OR NEW.collection IS NOT OLD.collection
  OR NEW.document_id IS NOT OLD.document_id OR NEW.position IS NOT OLD.position OR NEW.sha256 IS NOT OLD.sha256 OR NEW.small_sha256 IS NOT OLD.small_sha256
  OR NEW.width IS NOT OLD.width OR NEW.height IS NOT OLD.height OR NEW.small_width IS NOT OLD.small_width OR NEW.small_height IS NOT OLD.small_height
  OR NEW.media_type IS NOT OLD.media_type OR NEW.alt IS NOT OLD.alt OR NEW.added_at IS NOT OLD.added_at
BEGIN
 SELECT RAISE(ABORT, 'photos of an entry are replaced, not changed');
END;

-- A photo leaves with its entry or when others take its place. Its bytes are
-- then given up, unless a version of the App or another entry has the same;
-- the attachment sweep removes the file.
CREATE TRIGGER artifact_entry_photo_gone AFTER DELETE ON artifact_entry_photos
BEGIN
 DELETE FROM artifact_file_blobs WHERE workspace_id = OLD.workspace_id AND page_id = OLD.page_id AND sha256 IN (OLD.sha256, OLD.small_sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_version_files f WHERE f.workspace_id = OLD.workspace_id AND f.page_id = OLD.page_id AND f.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_photos p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.sha256 = artifact_file_blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM artifact_entry_photos p WHERE p.workspace_id = OLD.workspace_id AND p.page_id = OLD.page_id AND p.small_sha256 = artifact_file_blobs.sha256);
END;
