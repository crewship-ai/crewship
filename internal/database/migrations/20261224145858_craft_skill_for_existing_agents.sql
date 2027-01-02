-- Give every existing agent the bundled Crewship Craft playbook.
--
-- New agents have started with it since 2026-11-29; an agent created before
-- that never got it, so it does not know how to work with documents, Sheets
-- and Apps. This runs once. It never brings the playbook back where somebody
-- took it away, which shows in one of two ways:
--
--   * the journal holds skill.unassigned for that agent and this skill. An
--     entry naming a skill the catalogue no longer has counts too: after a
--     restore the entry can carry the id of another instance's copy;
--   * the agent still has another playbook it was created with. Such an agent
--     was created with Crewship Craft as well, so it was removed since. Rows
--     written at creation have an id starting with as_ ; a restored copy may
--     have new ids, so a default playbook added within a minute of the agent's
--     creation counts too. routine-author does not: the demo assigned that one
--     by hand long before it was a default.
--
-- An assignment that is only switched off is a row, and stays as it is.
-- Only the BUNDLED row is ever attached: a skill a workspace made under the
-- same name is neither BUNDLED nor without an owner.

-- An instance last started before the playbook existed has no catalogue row
-- yet. Name it here; the catalogue installer, which runs right after the
-- migrations, finds it by vendor and slug and fills in the text. When a
-- workspace's own skill already holds the name, nothing is added.
INSERT OR IGNORE INTO skills (id, name, slug, display_name, version, category, source,
                              vendor, runtime, scan_status, verification, pricing_tier)
SELECT 'sk_' || lower(hex(randomblob(12))), 'crewship-craft', 'crewship-craft', 'Crewship Craft', '0.0.0', 'PRODUCTIVITY', 'BUNDLED',
       'crewship', 'INSTRUCTIONS', 'CLEAN', 'VERIFIED', 'FREE'
 WHERE EXISTS (SELECT 1 FROM agents WHERE deleted_at IS NULL)
   AND NOT EXISTS (SELECT 1 FROM skills WHERE slug = 'crewship-craft' OR name = 'crewship-craft');

INSERT OR IGNORE INTO agent_skills (id, agent_id, skill_id, enabled, created_at)
SELECT 'as_' || lower(hex(randomblob(12))), a.id, craft.id, 1, strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
  FROM agents a
  JOIN skills craft ON craft.vendor = 'crewship' AND craft.slug = 'crewship-craft'
                   AND craft.source = 'BUNDLED' AND craft.workspace_id IS NULL
 WHERE a.deleted_at IS NULL
   AND NOT EXISTS (
       SELECT 1 FROM journal_entries j
        WHERE j.agent_id = a.id AND j.entry_type = 'skill.unassigned'
          AND CASE WHEN json_valid(j.payload) THEN
                json_extract(j.payload, '$.skill_id') = craft.id
                OR json_extract(j.payload, '$.skill_id') NOT IN (SELECT id FROM skills)
              ELSE 0 END)
   AND NOT EXISTS (
       SELECT 1 FROM agent_skills h JOIN skills s ON s.id = h.skill_id
        WHERE h.agent_id = a.id AND s.source = 'BUNDLED' AND s.vendor = 'crewship'
          AND (h.id LIKE 'as\_%' ESCAPE '\'
               OR (s.slug IN ('crewship-artifacts', 'crewship-excel')
                   AND abs(julianday(h.created_at) - julianday(a.created_at)) * 86400 <= 60)));
