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
--     instance administrator rather than handed to a guessed owner; the server
--     logs how many there are at startup.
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

-- Agents count only while live: a soft-deleted agent's assignment says
-- nothing about who uses the skill now.
--
-- 1. The journal names exactly one workspace as the one that brought the
--    skill in (an import, or a proposal approved from memory): that
--    workspace owns it, whoever has assigned it since. One pass over the
--    journal.
CREATE TEMP TABLE skill_owner_from_journal AS
SELECT CASE WHEN json_valid(payload) THEN json_extract(payload, '$.skill_id') END AS skill_id,
       MIN(CASE WHEN entry_type IN ('skill.imported', 'memory.skill_approved') THEN workspace_id END) AS importer,
       COUNT(DISTINCT CASE WHEN entry_type IN ('skill.imported', 'memory.skill_approved') THEN workspace_id END) AS importers,
       MIN(workspace_id) AS workspace_id,
       COUNT(DISTINCT workspace_id) AS workspaces
  FROM journal_entries
 WHERE entry_type IN ('skill.imported', 'memory.skill_approved', 'skill.assigned')
   AND workspace_id IS NOT NULL
 GROUP BY 1;

UPDATE skills
   SET workspace_id = (SELECT o.importer FROM skill_owner_from_journal o WHERE o.skill_id = skills.id)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND id IN (SELECT skill_id FROM skill_owner_from_journal WHERE importers = 1 AND skill_id IS NOT NULL)
   AND (SELECT o.importer FROM skill_owner_from_journal o WHERE o.skill_id = skills.id)
       IN (SELECT id FROM workspaces WHERE deleted_at IS NULL);

-- 2. Held by live agents of exactly one workspace: that workspace owns it.
UPDATE skills
   SET workspace_id = (SELECT MIN(a.workspace_id)
                         FROM agent_skills h JOIN agents a ON a.id = h.agent_id
                        WHERE h.skill_id = skills.id AND a.deleted_at IS NULL)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND (SELECT COUNT(DISTINCT a.workspace_id)
          FROM agent_skills h JOIN agents a ON a.id = h.agent_id
         WHERE h.skill_id = skills.id AND a.deleted_at IS NULL) = 1;

-- 3. Held by no live agent: the one workspace whose journal records
--    importing, approving or assigning it.
UPDATE skills
   SET workspace_id = (SELECT o.workspace_id FROM skill_owner_from_journal o WHERE o.skill_id = skills.id)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND NOT EXISTS (SELECT 1 FROM agent_skills h JOIN agents a ON a.id = h.agent_id
                    WHERE h.skill_id = skills.id AND a.deleted_at IS NULL)
   AND id IN (SELECT skill_id FROM skill_owner_from_journal WHERE workspaces = 1 AND skill_id IS NOT NULL)
   AND (SELECT o.workspace_id FROM skill_owner_from_journal o WHERE o.skill_id = skills.id)
       IN (SELECT id FROM workspaces WHERE deleted_at IS NULL);

DROP TABLE skill_owner_from_journal;

-- 4. Held by no live agent, no journal trace, and an author who belongs to
--    exactly one live workspace: that workspace.
UPDATE skills
   SET workspace_id = (SELECT MIN(m.workspace_id) FROM workspace_members m
                         JOIN workspaces w ON w.id = m.workspace_id AND w.deleted_at IS NULL
                        WHERE m.user_id = skills.author_id)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND author_id IS NOT NULL
   AND NOT EXISTS (SELECT 1 FROM agent_skills h JOIN agents a ON a.id = h.agent_id
                    WHERE h.skill_id = skills.id AND a.deleted_at IS NULL)
   AND (SELECT COUNT(DISTINCT m.workspace_id) FROM workspace_members m
          JOIN workspaces w ON w.id = m.workspace_id AND w.deleted_at IS NULL
         WHERE m.user_id = skills.author_id) = 1;

-- 5. Held by no live agent and nothing else to go on, on an instance with one
--    live workspace: it can only have come from that workspace.
UPDATE skills
   SET workspace_id = (SELECT id FROM workspaces WHERE deleted_at IS NULL)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND NOT EXISTS (SELECT 1 FROM agent_skills h JOIN agents a ON a.id = h.agent_id
                    WHERE h.skill_id = skills.id AND a.deleted_at IS NULL)
   AND (SELECT COUNT(*) FROM workspaces WHERE deleted_at IS NULL) = 1;

-- Whatever is left (a skill several workspaces use, or a generated or
-- bulk-imported one nothing above attributes) stays unowned. An instance
-- administrator gives it an owner with POST /api/v1/admin/skills/{skillId}/owner.
