-- Give every workspace-made skill an owning workspace.
--
-- The skills catalog was one table for the whole instance: a skill one
-- workspace imported or generated was listed, readable, and (for MANAGER and
-- above) replaceable from every other workspace. From now on a skill is one
-- of:
--
--   * BUNDLED (workspace_id NULL): ships with the binary, listed everywhere,
--     changeable from no workspace;
--   * owned (workspace_id set): visible and changeable only in that
--     workspace;
--   * unowned (workspace_id NULL, not BUNDLED): a row this migration could not
--     attribute to exactly one workspace. Only the workspaces whose agents
--     hold it can see it, and no workspace can change it. It is left for an
--     operator rather than handed to a guessed owner; the server logs how many
--     there are at startup.
--
-- The column has no REFERENCES clause on purpose. Workspaces are soft-deleted,
-- and the backup subsystem classifies tables by their foreign keys into
-- workspaces: skills stay an anchor table that a bundle carries only for the
-- agents that use them. A row whose workspace is gone is visible to no one.
--
-- Name and slug stay unique across the instance (column constraints that only
-- a table rebuild could relax), so an import in one workspace cannot reuse a
-- name another workspace already owns; it is refused instead of overwriting.
ALTER TABLE skills ADD COLUMN workspace_id TEXT;
CREATE INDEX IF NOT EXISTS idx_skill_workspace ON skills(workspace_id);

-- 1. Held by agents of exactly one workspace: that workspace owns it.
UPDATE skills
   SET workspace_id = (SELECT MIN(a.workspace_id)
                         FROM agent_skills h JOIN agents a ON a.id = h.agent_id
                        WHERE h.skill_id = skills.id)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND (SELECT COUNT(DISTINCT a.workspace_id)
          FROM agent_skills h JOIN agents a ON a.id = h.agent_id
         WHERE h.skill_id = skills.id) = 1;

-- 2. Held by no agent: the workspace whose journal records importing or
--    assigning it, when exactly one does. One pass over the journal.
CREATE TEMP TABLE skill_owner_from_journal AS
SELECT CASE WHEN json_valid(payload) THEN json_extract(payload, '$.skill_id') END AS skill_id,
       MIN(workspace_id) AS workspace_id,
       COUNT(DISTINCT workspace_id) AS workspaces
  FROM journal_entries
 WHERE entry_type IN ('skill.imported', 'skill.assigned')
 GROUP BY 1;

UPDATE skills
   SET workspace_id = (SELECT o.workspace_id FROM skill_owner_from_journal o WHERE o.skill_id = skills.id)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND NOT EXISTS (SELECT 1 FROM agent_skills h WHERE h.skill_id = skills.id)
   AND id IN (SELECT skill_id FROM skill_owner_from_journal WHERE workspaces = 1 AND skill_id IS NOT NULL);

DROP TABLE skill_owner_from_journal;

-- 3. Held by no agent and no journal trace, on an instance with one live
--    workspace: it can only have come from that workspace.
UPDATE skills
   SET workspace_id = (SELECT id FROM workspaces WHERE deleted_at IS NULL)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND NOT EXISTS (SELECT 1 FROM agent_skills h WHERE h.skill_id = skills.id)
   AND (SELECT COUNT(*) FROM workspaces WHERE deleted_at IS NULL) = 1;
