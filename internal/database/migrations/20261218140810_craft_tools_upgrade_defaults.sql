-- Older workspaces received disabled rollout defaults even when the
-- administrator had enabled Craft agents. Promote only untouched seeds.
-- Explicit workspace overrides and application settings still win.
UPDATE feature_flags SET enabled = 1
WHERE id = 'ff_' || key AND key IN (
 'craft_agent_tools_wordcraft','craft_agent_tools_gridcraft',
 'craft_agent_tools_cadcraft','craft_agent_tools_figcraft',
 'craft_agent_tools_pdfcraft','craft_agent_tools_gridcraft_structural'
) AND enabled = 0 AND percentage = 100 AND created_at = updated_at;
