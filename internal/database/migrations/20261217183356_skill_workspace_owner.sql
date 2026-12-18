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

-- Each step below proposes one workspace for a skill; the first step that
-- proposes one wins. A proposal becomes the owner only when no live agent of
-- ANY OTHER workspace holds the skill: an owner may change the skill, and
-- every agent that holds it runs what the owner writes. A skill other
-- workspaces still use stays unowned (visible to its holders, changeable by
-- no one), as a restore leaves it. Agents count as holders only while live: a
-- soft-deleted agent's assignment says nothing about who uses the skill now.
-- An agent is live here when its own deleted_at is NULL, even if its
-- workspace is deleted, so such an agent still keeps a skill unowned. The
-- administrator endpoint (POST /api/v1/admin/instance/skills/{skillId}/owner)
-- counts only agents of live workspaces, because it detaches what it counts.
CREATE TEMP TABLE skill_owner_candidate (
    skill_id     TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    step         INTEGER NOT NULL
);

-- Every workspace the journal links to a skill, deleted ones included: one
-- pass over the skill entries.
CREATE TEMP TABLE skill_owner_journal AS
SELECT skill_id,
       MIN(CASE WHEN entry_type IN ('skill.imported', 'memory.skill_approved') THEN workspace_id END) AS importer,
       COUNT(DISTINCT CASE WHEN entry_type IN ('skill.imported', 'memory.skill_approved') THEN workspace_id END) AS importers,
       MIN(workspace_id) AS workspace_id,
       COUNT(DISTINCT workspace_id) AS workspaces
  FROM (SELECT CASE WHEN json_valid(payload) THEN json_extract(payload, '$.skill_id') END AS skill_id,
               entry_type, workspace_id
          FROM journal_entries
         WHERE (entry_type LIKE 'skill.%' OR entry_type = 'memory.skill_approved')
           AND workspace_id IS NOT NULL)
 WHERE skill_id IS NOT NULL
 GROUP BY skill_id;
CREATE INDEX temp.idx_skill_owner_journal ON skill_owner_journal(skill_id);

-- 1. The journal names exactly one live workspace as the one that brought
--    the skill in (an import, or a proposal approved from memory).
INSERT OR IGNORE INTO skill_owner_candidate (skill_id, workspace_id, step)
SELECT s.id, j.importer, 1
  FROM skills s JOIN skill_owner_journal j ON j.skill_id = s.id
 WHERE s.workspace_id IS NULL AND s.source != 'BUNDLED'
   AND j.importers = 1
   AND j.importer IN (SELECT id FROM workspaces WHERE deleted_at IS NULL);

-- 2. Held by live agents of exactly one live workspace.
INSERT OR IGNORE INTO skill_owner_candidate (skill_id, workspace_id, step)
SELECT h.skill_id, MIN(a.workspace_id), 2
  FROM agent_skills h
  JOIN agents a ON a.id = h.agent_id AND a.deleted_at IS NULL
  JOIN skills s ON s.id = h.skill_id AND s.workspace_id IS NULL AND s.source != 'BUNDLED'
 GROUP BY h.skill_id
HAVING COUNT(DISTINCT a.workspace_id) = 1
   AND MIN(a.workspace_id) IN (SELECT id FROM workspaces WHERE deleted_at IS NULL);

-- 3. The journal links the skill to exactly one workspace, and it is live.
INSERT OR IGNORE INTO skill_owner_candidate (skill_id, workspace_id, step)
SELECT s.id, j.workspace_id, 3
  FROM skills s JOIN skill_owner_journal j ON j.skill_id = s.id
 WHERE s.workspace_id IS NULL AND s.source != 'BUNDLED'
   AND j.workspaces = 1
   AND j.workspace_id IN (SELECT id FROM workspaces WHERE deleted_at IS NULL);

-- 4. The author holds a full (not guest) membership in exactly one live
--    workspace.
INSERT OR IGNORE INTO skill_owner_candidate (skill_id, workspace_id, step)
SELECT s.id, MIN(m.workspace_id), 4
  FROM skills s
  JOIN workspace_members m ON m.user_id = s.author_id
                          AND COALESCE(m.access_mode, '') != 'restricted'
  JOIN workspaces w ON w.id = m.workspace_id AND w.deleted_at IS NULL
 WHERE s.workspace_id IS NULL AND s.source != 'BUNDLED' AND s.author_id IS NOT NULL
 GROUP BY s.id
HAVING COUNT(DISTINCT m.workspace_id) = 1;

-- 5. The instance has exactly one live workspace.
INSERT OR IGNORE INTO skill_owner_candidate (skill_id, workspace_id, step)
SELECT s.id, (SELECT id FROM workspaces WHERE deleted_at IS NULL), 5
  FROM skills s
 WHERE s.workspace_id IS NULL AND s.source != 'BUNDLED'
   AND (SELECT COUNT(*) FROM workspaces WHERE deleted_at IS NULL) = 1;

-- Steps 4 and 5 rest on no record of the skill at all, so they also stand
-- down when any other workspace, deleted or not, ever touched it: an agent of
-- it (live or deleted) holds the skill, or its journal mentions the skill. A
-- deleted tenant's skill is never handed to whoever is left.
UPDATE skills
   SET workspace_id = (SELECT c.workspace_id FROM skill_owner_candidate c WHERE c.skill_id = skills.id)
 WHERE workspace_id IS NULL
   AND source != 'BUNDLED'
   AND EXISTS (
       SELECT 1 FROM skill_owner_candidate c
        WHERE c.skill_id = skills.id
          AND NOT EXISTS (SELECT 1 FROM agent_skills h JOIN agents a ON a.id = h.agent_id
                           WHERE h.skill_id = c.skill_id AND a.deleted_at IS NULL
                             AND a.workspace_id IS NOT c.workspace_id)
          AND (c.step <= 3 OR (
               NOT EXISTS (SELECT 1 FROM agent_skills h JOIN agents a ON a.id = h.agent_id
                            WHERE h.skill_id = c.skill_id AND a.workspace_id IS NOT c.workspace_id)
               AND NOT EXISTS (SELECT 1 FROM skill_owner_journal j
                                WHERE j.skill_id = c.skill_id
                                  AND (j.workspaces > 1 OR j.workspace_id IS NOT c.workspace_id)))));

DROP TABLE skill_owner_journal;
DROP TABLE skill_owner_candidate;

-- Whatever is left (a skill several workspaces use, one another workspace
-- still uses, a deleted tenant's, or a generated or bulk-imported one nothing
-- above attributes) stays unowned. An instance administrator gives it an
-- owner with POST /api/v1/admin/instance/skills/{skillId}/owner.
