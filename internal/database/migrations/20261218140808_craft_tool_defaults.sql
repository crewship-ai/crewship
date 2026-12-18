-- Only initialize an unprovisioned instance. Existing installations retain
-- their rollout choices and workspace overrides. The application policy,
-- verified package, live engine capabilities and document consent still apply.
UPDATE feature_flags SET enabled = 1
WHERE id = 'ff_' || key AND key IN (
 'craft_agent_tools_wordcraft','craft_agent_tools_gridcraft',
 'craft_agent_tools_cadcraft','craft_agent_tools_figcraft','craft_agent_tools_pdfcraft'
) AND enabled = 0 AND percentage = 100 AND created_at = updated_at
AND NOT EXISTS (SELECT 1 FROM users)
AND NOT EXISTS (SELECT 1 FROM workspaces)
AND NOT EXISTS (SELECT 1 FROM feature_flag_overrides WHERE flag_id = feature_flags.id);

INSERT OR IGNORE INTO feature_flags (id,key,description,enabled,percentage)
SELECT 'ff_craft_agent_tools_gridcraft_structural','craft_agent_tools_gridcraft_structural',
       'Allow structural tools on qualified GridCraft engines.',
       CASE WHEN EXISTS (SELECT 1 FROM users) OR EXISTS (SELECT 1 FROM workspaces) THEN 0 ELSE 1 END,100;
