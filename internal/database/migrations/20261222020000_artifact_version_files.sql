-- Files attached to artifact versions (photos, PDFs and other binaries).
--
-- The bytes live on disk in the content-addressed attachment tree
-- (attachments/<workspace>/<sha[:2]>/<sha>); these tables hold which bytes a
-- Page owns and the immutable file list of every version. The attachment sweep
-- and both backup kinds read artifact_file_blobs, so a file stays on disk and in
-- backups for as long as its Page does.
CREATE TABLE artifact_file_blobs (
 workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
 page_id TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
 sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
 size_bytes INTEGER NOT NULL CHECK(size_bytes>=0),
 PRIMARY KEY(workspace_id,page_id,sha256)
);
CREATE INDEX idx_artifact_file_blobs_digest ON artifact_file_blobs(workspace_id,sha256);
-- source_crew_id and source_path record where a file was copied from. They are
-- shown only to the artifact's owner and workspace administrators.
-- source_user_id is the person who added the file or for whom an agent did; an
-- identity erasure finds the origin by it, and no response carries it. Both ids
-- are soft references, so deleting the crew or the person does not touch
-- published versions.
CREATE TABLE artifact_version_files (
 workspace_id TEXT NOT NULL,
 page_id TEXT NOT NULL,
 version INTEGER NOT NULL,
 path TEXT NOT NULL CHECK(length(path) BETWEEN 1 AND 512),
 sha256 TEXT NOT NULL,
 media_type TEXT NOT NULL CHECK(length(media_type) BETWEEN 1 AND 255),
 source_crew_id TEXT,
 source_path TEXT,
 source_user_id TEXT,
 PRIMARY KEY(workspace_id,page_id,version,path),
 FOREIGN KEY(workspace_id,page_id,version) REFERENCES artifact_versions(workspace_id,page_id,version) ON DELETE CASCADE,
 FOREIGN KEY(workspace_id,page_id,sha256) REFERENCES artifact_file_blobs(workspace_id,page_id,sha256)
);
-- Deleting a Page checks every blob against this table. The digest leads: it is
-- the one column of that key the primary key cannot narrow by.
CREATE INDEX idx_artifact_version_files_digest ON artifact_version_files(sha256,workspace_id,page_id);
CREATE TRIGGER artifact_file_blob_scope BEFORE INSERT ON artifact_file_blobs
WHEN NOT EXISTS(SELECT 1 FROM pages WHERE id=NEW.page_id AND workspace_id=NEW.workspace_id)
BEGIN SELECT RAISE(ABORT,'artifact page workspace mismatch'); END;
CREATE TRIGGER artifact_file_blob_immutable BEFORE UPDATE ON artifact_file_blobs
BEGIN SELECT RAISE(ABORT,'artifact files are immutable'); END;
-- The one permitted change is forgetting where a file came from, which an
-- identity erasure needs. What a version contains never changes.
CREATE TRIGGER artifact_version_file_immutable BEFORE UPDATE ON artifact_version_files
WHEN NEW.source_crew_id IS NOT NULL OR NEW.source_path IS NOT NULL OR NEW.source_user_id IS NOT NULL
 OR NEW.workspace_id IS NOT OLD.workspace_id OR NEW.page_id IS NOT OLD.page_id OR NEW.version IS NOT OLD.version
 OR NEW.path IS NOT OLD.path OR NEW.sha256 IS NOT OLD.sha256 OR NEW.media_type IS NOT OLD.media_type
BEGIN SELECT RAISE(ABORT,'artifact version files are immutable'); END;

-- Files count against the aggregate artifact storage budget; the expressions
-- are storageLaterSourcesSQL's. Blob rows are never updated.
CREATE TRIGGER artifact_file_blobs_storage_insert AFTER INSERT ON artifact_file_blobs BEGIN INSERT INTO artifact_storage_charge VALUES('i',NULL,NEW.workspace_id,0,coalesce(NEW.size_bytes,0)+coalesce(length(CAST(NEW.sha256 AS BLOB)),0)+128); END;
CREATE TRIGGER artifact_file_blobs_storage_delete AFTER DELETE ON artifact_file_blobs BEGIN INSERT INTO artifact_storage_charge VALUES('d',OLD.workspace_id,NULL,coalesce(OLD.size_bytes,0)+coalesce(length(CAST(OLD.sha256 AS BLOB)),0)+128,0); END;
CREATE TRIGGER artifact_version_files_storage_insert AFTER INSERT ON artifact_version_files BEGIN INSERT INTO artifact_storage_charge VALUES('i',NULL,NEW.workspace_id,0,coalesce(length(CAST(NEW.path AS BLOB)),0)+coalesce(length(CAST(NEW.sha256 AS BLOB)),0)+coalesce(length(CAST(NEW.media_type AS BLOB)),0)+coalesce(length(CAST(NEW.source_crew_id AS BLOB)),0)+coalesce(length(CAST(NEW.source_path AS BLOB)),0)+coalesce(length(CAST(NEW.source_user_id AS BLOB)),0)+128); END;
CREATE TRIGGER artifact_version_files_storage_delete AFTER DELETE ON artifact_version_files BEGIN INSERT INTO artifact_storage_charge VALUES('d',OLD.workspace_id,NULL,coalesce(length(CAST(OLD.path AS BLOB)),0)+coalesce(length(CAST(OLD.sha256 AS BLOB)),0)+coalesce(length(CAST(OLD.media_type AS BLOB)),0)+coalesce(length(CAST(OLD.source_crew_id AS BLOB)),0)+coalesce(length(CAST(OLD.source_path AS BLOB)),0)+coalesce(length(CAST(OLD.source_user_id AS BLOB)),0)+128,0); END;
CREATE TRIGGER artifact_version_files_storage_update AFTER UPDATE ON artifact_version_files BEGIN INSERT INTO artifact_storage_charge VALUES('u',OLD.workspace_id,NEW.workspace_id,coalesce(length(CAST(OLD.path AS BLOB)),0)+coalesce(length(CAST(OLD.sha256 AS BLOB)),0)+coalesce(length(CAST(OLD.media_type AS BLOB)),0)+coalesce(length(CAST(OLD.source_crew_id AS BLOB)),0)+coalesce(length(CAST(OLD.source_path AS BLOB)),0)+coalesce(length(CAST(OLD.source_user_id AS BLOB)),0)+128,coalesce(length(CAST(NEW.path AS BLOB)),0)+coalesce(length(CAST(NEW.sha256 AS BLOB)),0)+coalesce(length(CAST(NEW.media_type AS BLOB)),0)+coalesce(length(CAST(NEW.source_crew_id AS BLOB)),0)+coalesce(length(CAST(NEW.source_path AS BLOB)),0)+coalesce(length(CAST(NEW.source_user_id AS BLOB)),0)+128); END;
