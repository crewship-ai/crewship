package database

const craftAssignmentAction = "Past removal is unknown when records are missing. Use crewship skill assign or unassign with crewship-craft and the agent slug. Changed agent setups may require fresh automation confirmation."

// After the author migration only an outstanding confirmation is actionable.
func unconfirmedAutomation(code string) string {
	switch code {
	case "agent_schedules":
		return " AND schedule_set_by_user_id IS NULL"
	case "routine_schedules":
		return " AND creator_setup_sha256 IS NULL"
	case "agent_webhooks":
		return " AND webhook_secret_set_by_user_id IS NULL"
	}
	return ""
}

const unsavedDocumentLimitAction = "Without a saved policy the default rises from 3 to 25 documents per chat run. Review access and lower it with crewship workspace artifact-policy set --chat-run-create-limit 3 and the reviewed version, switch and crews."

// Only return counts. In particular, do not extract webhook secrets,
// credential values, email addresses or journal payloads into Go.
var upgradeWarnings = []struct {
	version             int
	code, query, action string
}{
	{documentCapVersion, "document_limit", `SELECT count(*) FROM workspace_artifact_creation_policy p
 WHERE chat_run_create_limit=3 AND NOT EXISTS(SELECT 1 FROM audit_logs l
 WHERE l.workspace_id=p.workspace_id AND l.action='workspace.artifact_creation_policy.update'
 AND CASE WHEN json_valid(l.metadata) THEN json_extract(l.metadata,'$.previous.limits.chat_run_create_limit')<>3
 AND json_extract(l.metadata,'$.current.limits.chat_run_create_limit')=3 ELSE 0 END)`,
		"Confirm the three-document limit before accepting a default of 25."},
	{documentCapVersion, "unsaved_document_limit", `SELECT count(*) FROM workspaces w WHERE w.deleted_at IS NULL
 AND NOT EXISTS(SELECT 1 FROM workspace_artifact_creation_policy p WHERE p.workspace_id=w.id)`,
		unsavedDocumentLimitAction},
	// rc.5 has no skills.workspace_id yet. Include potential assignments when
	// the catalog entry will only be created by the pending migration.
	{craftSkillVersion, "craft_candidates", `SELECT count(*) FROM agents a
 WHERE a.deleted_at IS NULL
 AND (EXISTS(SELECT 1 FROM skills WHERE vendor='crewship' AND slug='crewship-craft' AND source='BUNDLED')
 OR NOT EXISTS(SELECT 1 FROM skills WHERE slug='crewship-craft' OR name='crewship-craft'))
 AND NOT EXISTS(SELECT 1 FROM agent_skills h JOIN skills s ON s.id=h.skill_id
 WHERE h.agent_id=a.id AND s.source='BUNDLED' AND s.vendor='crewship' AND
 (s.slug='crewship-craft' OR h.id LIKE 'as\_%' ESCAPE '\' OR (s.slug IN ('crewship-artifacts','crewship-excel')
 AND abs(julianday(h.created_at)-julianday(a.created_at))*86400<=60)))
 AND NOT EXISTS(SELECT 1 FROM journal_entries j WHERE j.agent_id=a.id AND j.entry_type='skill.unassigned'
 AND CASE WHEN json_valid(j.payload) THEN json_extract(j.payload,'$.skill_id') IN
 (SELECT id FROM skills WHERE vendor='crewship' AND slug='crewship-craft' AND source='BUNDLED')
 OR json_extract(j.payload,'$.skill_id') NOT IN (SELECT id FROM skills) ELSE 0 END)`,
		"Agents that would newly receive the bundled Craft skill. " + craftAssignmentAction},
	{20261224110000, "agent_schedules", `SELECT count(*) FROM agents WHERE deleted_at IS NULL AND schedule_enabled=1`,
		"Have an authorized member save each agent schedule again and verify artifact access."},
	{20261224110000, "routine_schedules", `SELECT count(*) FROM pipeline_schedules WHERE deleted_at IS NULL AND enabled=1`,
		"Have an authorized member save each routine schedule again and verify artifact access."},
	{20261224110000, "agent_webhooks", `SELECT count(*) FROM agents WHERE deleted_at IS NULL AND webhook_secret>''`,
		"Confirm or reissue each webhook and verify artifact access."},
	{20261211100200, "invalid_credential_links", `SELECT count(*) FROM (
 SELECT credential_id FROM agent_credentials UNION ALL SELECT credential_id FROM credential_bindings
 UNION ALL SELECT credential_id FROM credential_crews UNION ALL SELECT credential_id FROM agent_mcp_bindings WHERE credential_id>''
 ) b WHERE NOT EXISTS(SELECT 1 FROM credentials c WHERE c.id=b.credential_id AND c.deleted_at IS NULL)`,
		"Review links to missing or deleted credentials before cleanup."},
	{20261217182900, "email_collisions", `SELECT count(*) FROM (SELECT 1 FROM users GROUP BY lower(email) HAVING count(*)>1)`,
		"Resolve case-colliding account groups and verify sign-in using the exact stored spelling."},
	{20261218140802, "new_craft_tools", `WITH seeds(key) AS (VALUES ('craft_agent_tools_wordcraft'),('craft_agent_tools_gridcraft'),
 ('craft_agent_tools_cadcraft'),('craft_agent_tools_figcraft'),('craft_agent_tools_pdfcraft'))
 SELECT count(*) FROM seeds s WHERE NOT EXISTS(SELECT 1 FROM feature_flags f WHERE f.key=s.key OR f.id='ff_'||s.key)`,
		"Review new Craft tool defaults. These flags have no previous setting."},
	{20261218140808, "new_grid_structural", `SELECT NOT EXISTS(SELECT 1 FROM feature_flags WHERE key='craft_agent_tools_gridcraft_structural' OR id='ff_craft_agent_tools_gridcraft_structural')`,
		"Review the new GridCraft structural tools default."},
	{20261224070000, "new_deck_tools", `SELECT NOT EXISTS(SELECT 1 FROM feature_flags WHERE key='craft_agent_tools_deckcraft' OR id='ff_craft_agent_tools_deckcraft')`,
		"Review the new DeckCraft tools default. This flag has no previous setting."},
	{craftToolsVersion, "craft_tools", `SELECT count(*) FROM feature_flags WHERE id='ff_'||key AND key IN
 ('craft_agent_tools_wordcraft','craft_agent_tools_gridcraft','craft_agent_tools_cadcraft','craft_agent_tools_figcraft',
 'craft_agent_tools_pdfcraft','craft_agent_tools_gridcraft_structural') AND enabled=0 AND percentage=100 AND created_at=updated_at`,
		"Confirm existing disabled Craft tool defaults before enabling them."},
	{deckToolsVersion, "deck_tools", `SELECT count(*) FROM feature_flags WHERE id='ff_craft_agent_tools_deckcraft' AND key='craft_agent_tools_deckcraft'
 AND enabled=0 AND percentage=100 AND created_at=updated_at`, "Confirm the existing disabled DeckCraft default."},
	{dashboardVersion, "dashboard_data", `SELECT count(*) FROM feature_flags WHERE id='ff_artifact_dashboard_data' AND key='artifact_dashboard_data'
 AND enabled=0 AND updated_at=created_at AND NOT EXISTS (SELECT 1 FROM feature_flags i WHERE i.key='artifact_interactive'
 AND (i.enabled<>0 OR EXISTS (SELECT 1 FROM feature_flag_overrides o WHERE o.flag_id=i.id AND o.enabled<>0)))`,
		"Confirm the disabled Dashboard data default."},
	{agentAccessVersion, "agent_access", `SELECT count(*) FROM feature_flags WHERE id='ff_artifact_agent_access_modes' AND key='artifact_agent_access_modes'
 AND enabled=0 AND updated_at=created_at`, "Confirm the disabled artifact access modes default."},
}
