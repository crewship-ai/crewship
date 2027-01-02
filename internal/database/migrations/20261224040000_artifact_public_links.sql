-- A public link opens the App of a release to anyone who has the address, to
-- read only and without a sign-in. It belongs to the approved release: a later
-- approval keeps it, turning it off forgets the address for good, and turning
-- it on again makes another one.
--
-- public_without_json names files of the release (attached files and drawings)
-- that only clients with a link of their own get, until the owner confirms them.
ALTER TABLE artifact_client_releases ADD COLUMN public_id TEXT CHECK (length(public_id) >= 22);
ALTER TABLE artifact_client_releases ADD COLUMN public_at TEXT CHECK ((public_at IS NULL) = (public_id IS NULL));
ALTER TABLE artifact_client_releases ADD COLUMN public_without_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(public_without_json) AND json_type(public_without_json) = 'array');
CREATE UNIQUE INDEX idx_artifact_client_releases_public ON artifact_client_releases(public_id) WHERE public_id IS NOT NULL;

-- Another owner decides anew, also when the App comes back to the one before.
-- Written to the audit log here, because an owner changes in several ways.
CREATE TRIGGER artifact_public_link_page_owner AFTER UPDATE OF workspace_id, owner_user_id, owner_crew_id ON pages
WHEN (OLD.workspace_id IS NOT NEW.workspace_id OR OLD.owner_user_id IS NOT NEW.owner_user_id OR OLD.owner_crew_id IS NOT NEW.owner_crew_id)
  AND EXISTS (SELECT 1 FROM artifact_client_releases WHERE page_id = NEW.id AND public_id IS NOT NULL)
BEGIN
 UPDATE artifact_client_releases SET public_id = NULL, public_at = NULL WHERE page_id = NEW.id;
 INSERT INTO audit_logs(id, workspace_id, user_id, action, entity_type, entity_id, metadata, created_at)
  SELECT lower(hex(randomblob(16))), w.id, NULL, 'artifact.public_link_off', 'page', NEW.id, json_object('reason', 'owner_changed'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
  FROM workspaces w WHERE w.id = NEW.workspace_id;
END;

INSERT INTO feature_flags(id,key,description,enabled,created_at,updated_at)
 VALUES('ff_artifact_public_links','artifact_public_links','Public links: anyone with the link can read one App; also needs artifact_client_links',0,datetime('now'),datetime('now'))
 ON CONFLICT(key) DO NOTHING;
