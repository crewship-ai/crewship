-- A removed workspace member stays removed when an older backup is restored.
--
-- Removing a member deletes the workspace_members row and the person's
-- crew_members rows in that workspace, so a restore had nothing to consult and
-- landed the bundle's membership again, with the role it had when the bundle
-- was made. The removal is remembered here, in the transaction that removes
-- the member, and a workspace or crew restore skips the bundle's membership
-- rows for a removal made after the bundle.
--
-- Target-local, like page_grant_retired_issuances: no foreign key, so a
-- replacing restore leaves it, and it never travels in a workspace or crew
-- bundle. removed_at is RFC 3339 UTC.
--
-- Every statement is IF NOT EXISTS: development databases ran this same
-- migration under its earlier number 20261211000117, and must take it again
-- under this one without failing or losing their rows.
CREATE TABLE IF NOT EXISTS workspace_member_removals (
 workspace_id TEXT NOT NULL,
 user_id TEXT NOT NULL,
 removed_at TEXT NOT NULL,
 removed_by TEXT,
 PRIMARY KEY(workspace_id,user_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_workspace_member_removals_user ON workspace_member_removals(user_id);

-- Becoming a member again, by any path, ends the removal.
CREATE TRIGGER IF NOT EXISTS workspace_member_removal_cleared AFTER INSERT ON workspace_members
BEGIN
 DELETE FROM workspace_member_removals WHERE workspace_id=NEW.workspace_id AND user_id=NEW.user_id;
END;

CREATE TRIGGER IF NOT EXISTS workspace_member_removal_user_deleted AFTER DELETE ON users
BEGIN
 DELETE FROM workspace_member_removals WHERE user_id=OLD.id;
 UPDATE workspace_member_removals SET removed_by=NULL WHERE removed_by=OLD.id;
END;
