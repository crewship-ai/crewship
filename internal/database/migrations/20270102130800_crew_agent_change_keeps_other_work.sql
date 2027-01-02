-- A change to one agent of a crew moved the access revision of everybody with a
-- grant to that crew, and so ended all their work, also with other agents.
-- An agent that joins only adds rights, so it ends nothing. One that leaves ends
-- the work that uses it. A revoked attempt never comes back, also when the agent
-- does. Completed attempts count as well: a guest's routine rests on one. What
-- follows from a revoked attempt ends through access_context_source_revocation.
DROP TRIGGER access_crew_agent_insert;
DROP TRIGGER access_crew_agent_scope;
DROP TRIGGER access_crew_agent_delete;

CREATE TRIGGER access_crew_agent_scope BEFORE UPDATE OF crew_id,workspace_id,deleted_at ON agents
WHEN OLD.crew_id IS NOT NEW.crew_id OR OLD.workspace_id IS NOT NEW.workspace_id
 OR (OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL)
BEGIN
 UPDATE access_attempts SET revoked_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
 WHERE revoked_at IS NULL AND workspace_id=OLD.workspace_id
 AND (agent_id=OLD.id OR EXISTS(SELECT 1 FROM json_each(rights) r
  WHERE json_extract(r.value,'$.kind')='agent' AND json_extract(r.value,'$.id')=OLD.id));
END;
CREATE TRIGGER access_crew_agent_delete BEFORE DELETE ON agents WHEN OLD.deleted_at IS NULL
BEGIN
 UPDATE access_attempts SET revoked_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
 WHERE revoked_at IS NULL AND workspace_id=OLD.workspace_id
 AND (agent_id=OLD.id OR EXISTS(SELECT 1 FROM json_each(rights) r
  WHERE json_extract(r.value,'$.kind')='agent' AND json_extract(r.value,'$.id')=OLD.id));
END;
