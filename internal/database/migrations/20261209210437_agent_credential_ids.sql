-- A crew deployed from a template linked its agents' credentials without an id
-- (crew_templates.go autoAssignCredentials). id is a TEXT PRIMARY KEY on a rowid
-- table, so SQLite stored NULL. A grant without an id cannot be revoked or
-- audited, and the revoke on agent, crew and workspace delete refused it, so
-- such a workspace could not be deleted.
--
-- Give every such grant an id, and fill the id of any later row that arrives
-- without one: a backup made before this fix restores the same rows.
UPDATE agent_credentials SET id = 'ac' || lower(hex(randomblob(12))) WHERE id IS NULL;

CREATE TRIGGER agent_credentials_fill_id
AFTER INSERT ON agent_credentials
WHEN NEW.id IS NULL
BEGIN
    UPDATE agent_credentials SET id = 'ac' || lower(hex(randomblob(12))) WHERE rowid = NEW.rowid;
END;
