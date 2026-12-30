package main

// finalAdminPlatformSchemaCatalog contains the last handler-audited response
// contracts for the platform/bootstrap surfaces. The component prefix is
// intentional: these are wire contracts for this audit, not reusable domain
// models whose names could collide with an independently audited catalog.
func finalAdminPlatformSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	numberSchema := func() map[string]any { return map[string]any{"type": "number"} }
	nullable := func(s map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range s {
			out[k] = v
		}
		out["nullable"] = true
		return out
	}
	// Variadic `required`, matching schemas_core.go. Without it this file's
	// schemas cannot say which properties a response always carries, so a body
	// with every field renamed validates against them — see
	// docs/specs/response-shape-contract.md.
	object := func(p map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": p}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	array := func(i map[string]any) map[string]any { return map[string]any{"type": "array", "items": i} }
	ref := func(n string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + n} }

	model := object(map[string]any{"id": str(), "display_name": str(), "provider": str()})
	featureFlag := object(map[string]any{
		"id": str(), "key": str(), "description": nullable(str()), "enabled": boolean(),
		"percentage": integer(), "created_at": str(), "updated_at": str(), "override_enabled": nullable(boolean()),
	})
	instanceSetting := object(map[string]any{"key": str(), "value": str(), "updated_at": str()})
	governance := object(map[string]any{
		"configured": boolean(), "enabled": boolean(), "security_contact_user_id": str(), "deny_notify_min_risk": integer(),
		"watch_spec": str(), "watch_presets": array(str()), "require_second_approver": boolean(),
		"gov_model_provider": str(), "gov_model_id": str(), "auto_lease_seconds": integer(), "gov_model_credential_id": str(),
		"behavior_sample_every": integer(),
		"effective_second_approver": object(map[string]any{
			"min_security_level": integer(), "min_security_level_label": str(), "source": str(),
			"tier_floor_security_level": integer(), "tier_floor_label": str(),
		}),
		"warning": str(),
	})
	backupEntry := object(map[string]any{
		"path": str(), "file_name": str(), "size_bytes": integer(), "scope": str(), "scope_level": str(),
		"encrypted": boolean(), "created_at": str(), "format_version": integer(),
	})
	backupStatus := object(map[string]any{"held": boolean(), "workspace_id": str(), "acquired_by": str(), "acquired_at": str(), "expires_at": str(), "service_maintenance": array(object(map[string]any{"crew_id": str(), "crew_slug": str(), "operation": str(), "created_at": str(), "producer_live": boolean()}, "crew_id", "crew_slug", "operation", "created_at", "producer_live"))}, "held", "service_maintenance")
	// One table whose recorded row count disagrees with what was actually
	// found (backup.TableRowCountMismatch). Shared by verify and restore.
	rowCountMismatch := object(map[string]any{"table": str(), "recorded": integer(), "actual": integer()}, "table", "recorded", "actual")
	// One table whose source held workspace rows the bundle did not export
	// (backup.ScopeShortfall), found by the create-time scope reconciliation.
	scopeShortfall := object(map[string]any{"table": str(), "reachable": integer(), "missing": integer()}, "table", "reachable", "missing")
	// manifest is backup.Manifest; only the fields a client acts on are
	// spelled out. contents.table_row_counts is the per-table count the
	// completeness check compares against (#2009).
	// One gap in a bundle or a restore (backup.IncompleteItem). kind is
	// open-ended: attachment_missing, memory_blob_missing, container_missing,
	// attachment_conflict today; readers must tolerate new kinds.
	personMatch := object(map[string]any{
		"bundle_id": str(), "bundle_email": str(), "server_id": str(), "server_email": str(), "roles": nullable(array(str())),
	}, "bundle_id", "bundle_email", "server_id", "server_email", "roles")
	crewFiles := object(map[string]any{
		"crew": str(), "added": integer(), "kept": integer(), "memory_added": integer(), "memory_files": array(str()),
	}, "crew", "added", "kept", "memory_added", "memory_files")
	incompleteItem := object(map[string]any{"kind": str(), "detail": str(), "count": integer(), "workspace": str()}, "kind", "detail", "count")
	manifest := nullable(object(map[string]any{
		"format_version": integer(), "crewship_version_at_backup": str(), "schema_migration_versions": array(integer()),
		"scope": str(), "scope_level": str(), "compatible_targets": array(str()), "created_at": str(),
		"contents": object(map[string]any{
			"table_row_counts": map[string]any{"type": "object", "additionalProperties": integer()},
			// #2009: the independent completeness derivation recorded at create.
			"scope_reconciliation": object(map[string]any{"checked": boolean(), "skip_reason": str(), "tables": integer(), "shortfalls": array(scopeShortfall)}, "checked", "tables"),
			"attachments_included": integer(), "attachments_missing": integer(),
			"memory_blobs_included": integer(), "memory_blobs_missing": integer(),
			"missing_container_crews": array(str()),
			"incomplete":              array(incompleteItem),
			// Complete container environments (Track E): per crew, the
			// platform and the layer digests it needs.
			"environments": array(object(map[string]any{
				"crew": str(), "id": str(), "platform": str(), "blobs": array(str()), "bytes": integer(), "inline": boolean(),
			}, "crew", "id", "platform", "blobs", "bytes")),
		}),
	}))
	// One crew's complete environment on restore (backup.EnvironmentOutcome):
	// result restored | rebuilt | skipped, and what was not carried over.
	envOutcome := object(map[string]any{
		"crew": str(), "result": str(), "reason": str(), "image": str(), "container": str(),
		"volumes": array(str()), "unsafe": array(str()), "notes": array(str()),
	}, "crew", "result", "unsafe")
	// backupVerifyResponse (internal/api/backup_query.go). completeness_checked
	// false means "not evaluated" — see completeness_skip_reason — never
	// "confirmed complete".
	backupVerify := object(map[string]any{
		"valid": boolean(), "size_bytes": integer(), "manifest": manifest, "error": str(),
		"completeness_checked": boolean(), "completeness_skip_reason": str(), "table_row_count_mismatches": nullable(array(rowCountMismatch)),
		"scope_shortfalls": nullable(array(scopeShortfall)),
	}, "valid", "size_bytes", "manifest", "error", "completeness_checked", "completeness_skip_reason", "table_row_count_mismatches", "scope_shortfalls")
	backupCreate := object(map[string]any{"path": str(), "size_bytes": integer(), "payload_sha256": str(), "format_version": integer(), "scope": str(), "scope_level": str(), "created_at": str(), "encrypted": boolean(),
		// #2612: provisioned crews whose container was absent at create
		// time — the bundle carries DB rows only for them.
		"missing_container_crews": nullable(array(str())),
		// Attachment files carried / not carried, and every recorded gap.
		"attachments_included": integer(), "attachments_missing": integer(),
		"incomplete": nullable(array(incompleteItem))},
		"path", "size_bytes", "payload_sha256", "format_version", "scope", "scope_level", "created_at", "encrypted", "missing_container_crews",
		"attachments_included", "attachments_missing", "incomplete")
	backupRotate := object(map[string]any{"deleted": array(str()), "dry_run": boolean()})
	// backupRestoreResponse (internal/api/backup.go). restored_ws is the
	// restored workspace's SLUG — it is what the CLI prints as `workspace=`,
	// and RestoreResult.RestoredWs is a string. It was declared boolean
	// here, so every client generated from this spec typed the one field an
	// operator actually reads wrong.
	backupRestore := object(map[string]any{
		"manifest": manifest, "restored_ws": str(), "restored_workspace_id": str(), "crews_count": integer(), "crews_restored": integer(),
		"rows_inserted": integer(), "docker_phase_skipped": boolean(), "dropped_crew_filesystems": nullable(array(str())),
		"security_level_clamped": integer(),
		"security_level_clamps":  nullable(array(object(map[string]any{"credential_id": str(), "name": str(), "from": str(), "to": integer()}))),
		// Schema skew: values discarded because the bundle named a column
		// this instance's schema does not have (#2034). Spelled out rather
		// than left as a bare object — the whole point of the field is that
		// a client can act on WHICH table lost WHAT.
		"columns_dropped": integer(),
		"dropped_columns": nullable(array(object(map[string]any{"table": str(), "column": str(), "rows": integer()}))),
		// Pre-#1797 issue_counters rows translated instead of lost (#2034).
		"issue_counters_migrated": integer(),
		// #2009: payload-vs-manifest and inserted-vs-manifest comparisons.
		"payload_row_count_mismatches": nullable(array(rowCountMismatch)),
		"rows_inserted_shortfalls":     nullable(array(rowCountMismatch)),
		// #2226: a forked restore re-signs the journal chain; zero on a
		// plain restore.
		"journal_entries_resigned":     integer(),
		"journal_checkpoints_resigned": integer(),
		// #2274: a forked restore re-mints every capability token it
		// carries (a fork does not inherit live capabilities); per-table
		// counts of what arrived with a fresh secret. nullable: a plain
		// restore re-keys nothing and reports nil, not an empty map.
		"capability_tokens_reminted": nullable(map[string]any{"type": "object", "additionalProperties": integer()}),
		// Attachment files written / already there / absent from the bundle /
		// left alone because different bytes sat at the path.
		"attachments_restored": integer(), "attachments_already_present": integer(),
		"attachments_missing": integer(), "attachments_conflicts": integer(),
		"incomplete": nullable(array(incompleteItem)),
		// Each crew's complete environment: restored, rebuilt or skipped.
		"environments": nullable(array(envOutcome)),
		// Users created here and the instance roles their bundle rows carried
		// but did not get; bundle rows kept out because the target had
		// revoked them, per table; crews that rebuild their environment; file
		// migrations re-applied to the restored rows.
		"users_created": integer(), "instance_roles_dropped": integer(),
		"revoked_rows_kept": nullable(map[string]any{"type": "object", "additionalProperties": integer()}),
		// Memberships and grants of the bundle, per table, that a restore does
		// not bring back, and people whose invitation waits for approval.
		"rights_not_restored": nullable(map[string]any{"type": "object", "additionalProperties": integer()}), "invitations_waiting": integer(),
		// Schedules, webhooks and automations that arrived switched off.
		"switched_off":         integer(),
		"work_ended":           integer(),
		"environment_rebuilds": nullable(array(str())),
		"migration_replays":    nullable(array(integer())),
		// Short addresses of artifacts that were not brought back.
		"addresses_kept_out": nullable(array(str())),
		// Whom the restore takes for an account here, and the code that
		// confirms exactly these (dry run).
		"people_to_confirm": array(personMatch), "confirm_people": str(),
		// Per crew, files that were missing and files that are here and stay;
		// per table, rows that are here and stay.
		// Artifacts that are here and stay whole, new names of returning ones,
		// and what does not come back as it was.
		"artifacts_kept": integer(), "artifacts_renamed": nullable(array(str())),
		"changes": array(object(map[string]any{
			"what": str(), "state": map[string]any{"type": "string", "enum": []string{"not_restored", "off", "restricted"}},
			"count": integer(), "names": array(str()), "next": str(),
		}, "what", "state", "count", "next")),
		"crew_files": array(crewFiles),
		"rows_here":  nullable(map[string]any{"type": "object", "additionalProperties": integer()}),
		// ok | partial | failed, and the restore_reports row it was recorded as.
		"result": str(), "report_id": str(),
	}, "manifest", "restored_ws", "restored_workspace_id", "crews_count", "crews_restored", "rows_inserted", "docker_phase_skipped",
		"dropped_crew_filesystems", "security_level_clamped", "security_level_clamps", "columns_dropped", "dropped_columns",
		"issue_counters_migrated", "payload_row_count_mismatches", "rows_inserted_shortfalls", "journal_entries_resigned", "journal_checkpoints_resigned",
		"capability_tokens_reminted", "attachments_restored", "attachments_already_present", "attachments_missing", "attachments_conflicts", "incomplete", "environments",
		"users_created", "instance_roles_dropped", "revoked_rows_kept", "rights_not_restored", "invitations_waiting", "switched_off", "work_ended", "environment_rebuilds", "migration_replays", "addresses_kept_out",
		"people_to_confirm", "confirm_people", "artifacts_kept", "artifacts_renamed", "changes", "crew_files", "rows_here", "result", "report_id")
	backupSelfTest := object(map[string]any{"ok": boolean(), "crew_id": str(), "crew_slug": str(), "canary_path": str(), "canary_bytes": integer(), "bundle_bytes": integer(), "elapsed_ms": integer(), "error": str()})
	backupMetrics := object(map[string]any{"created_total": integer(), "created_by_scope": map[string]any{"type": "object", "additionalProperties": integer()}, "failed_total": integer(), "failed_by_reason": map[string]any{"type": "object", "additionalProperties": integer()}, "restored_total": integer(), "size_bytes_total": integer(), "duration_seconds_p50": numberSchema(), "duration_seconds_p95": numberSchema(), "duration_seconds_mean": numberSchema(), "lock_held_seconds_by_workspace": map[string]any{"type": "object", "additionalProperties": integer()}})
	setup := object(map[string]any{
		"workspace_id": str(), "crew_id": str(), "agent_id": str(), "credential_id": str(),
		"agent_ids": array(str()), "agent_count": integer(),
	})
	oauthDiscovery := object(map[string]any{
		"auth_url": str(), "token_url": str(), "registration_endpoint": str(), "scopes": str(),
		"supports_dcr": boolean(), "supports_pkce": boolean(), "source": str(),
	})

	components := map[string]any{
		"FinalAdminPlatformModel":           model,
		"FinalAdminPlatformFeatureFlag":     featureFlag,
		"FinalAdminPlatformInstanceSetting": instanceSetting,
		"FinalAdminPlatformGovernance":      governance,
		"FinalAdminPlatformBackupEntry":     backupEntry,
		"FinalAdminPlatformBackupStatus":    backupStatus,
		"FinalAdminPlatformBackupVerify":    backupVerify,
		"FinalAdminPlatformBackupCreate":    backupCreate,
		"FinalAdminPlatformBackupRotate":    backupRotate,
		"FinalAdminPlatformBackupRestore":   backupRestore,
		"FinalAdminPlatformBackupSelfTest":  backupSelfTest,
		"FinalAdminPlatformBackupMetrics":   backupMetrics,
		"FinalAdminPlatformOnboardingSetup": setup,
		"FinalAdminPlatformOAuthDiscovery":  oauthDiscovery,
		"FinalAdminPlatformOAuthInitiate":   object(map[string]any{"auth_url": str(), "state": str()}),
		"FinalAdminPlatformOAuthExchange":   object(map[string]any{"status": str(), "credential_id": str()}),
		"FinalAdminPlatformOAuthLoopback":   object(map[string]any{"auth_url": str(), "loopback_port": integer(), "state": str()}),
		"FinalAdminPlatformOAuthAutoConnect": object(map[string]any{
			"status": str(), "auth_url": str(), "token_url": str(), "scopes": str(), "redirect_uri": str(),
			"credential_id": str(), "message": str(),
		}),
		"FinalAdminPlatformBootstrap":       object(map[string]any{"user_id": str(), "email": str(), "workspace_id": str(), "cli_token": str(), "session_pending": boolean()}),
		"FinalAdminPlatformMessage":         object(map[string]any{"ok": boolean(), "message": str()}),
		"FinalAdminPlatformWsToken":         object(map[string]any{"token": str()}),
		"FinalAdminPlatformFeatureOverride": object(map[string]any{"key": str(), "enabled": boolean()}),
		"FinalAdminPlatformRateLimitState": object(map[string]any{
			"key": str(), "group": str(), "display_name": str(), "description": str(), "unit": str(),
			"min": integer(), "max": integer(), "default": integer(), "value": integer(), "overridden": boolean(),
		}),
	}

	routes := map[string]DomainSchema{
		"GET /api/v1/admin/backups":                         {Response: object(map[string]any{"data": array(ref("FinalAdminPlatformBackupEntry"))})},
		"POST /api/v1/admin/backups":                        {Response: ref("FinalAdminPlatformBackupCreate")},
		"GET /api/v1/admin/backups/status":                  {Response: ref("FinalAdminPlatformBackupStatus")},
		"GET /api/v1/admin/backups/verify":                  {Response: ref("FinalAdminPlatformBackupVerify")},
		"GET /api/v1/admin/instance/backups/bundles/verify": {Response: ref("FinalAdminPlatformBackupVerify")},
		"GET /api/v1/admin/backups/metrics":                 {Response: ref("FinalAdminPlatformBackupMetrics")},
		"POST /api/v1/admin/backups/rotate":                 {Response: ref("FinalAdminPlatformBackupRotate")},
		"POST /api/v1/admin/backups/restore":                {Response: ref("FinalAdminPlatformBackupRestore")},
		"POST /api/v1/admin/backups/self-test":              {Response: ref("FinalAdminPlatformBackupSelfTest")},
		"GET /api/v1/admin/keeper/governance":               {Response: ref("FinalAdminPlatformGovernance")},
		"PUT /api/v1/admin/keeper/governance":               {Response: ref("FinalAdminPlatformGovernance")},
		"GET /api/v1/admin/rate-limits":                     {Response: object(map[string]any{"limiters": array(ref("FinalAdminPlatformRateLimitState"))})},
		"PUT /api/v1/admin/rate-limits/{key}":               {Response: ref("FinalAdminPlatformRateLimitState")},
		"DELETE /api/v1/admin/rate-limits/{key}":            {Response: ref("FinalAdminPlatformRateLimitState")},
		"POST /api/v1/auth/forgot":                          {Response: ref("FinalAdminPlatformMessage")},
		"POST /api/v1/auth/reset":                           {Response: object(map[string]any{"ok": boolean()})},
		"POST /api/v1/auth/signup":                          {Response: ref("FinalAdminPlatformMessage")},
		"GET /api/v1/auth/google/status":                    {Response: object(map[string]any{"enabled": boolean()})},
		"POST /api/v1/bootstrap":                            {Response: ref("FinalAdminPlatformBootstrap")},
		"GET /api/v1/ws-token":                              {Response: ref("FinalAdminPlatformWsToken")},
		"GET /api/v1/onboarding/status":                     {Response: object(map[string]any{"completed": boolean()})},
		"POST /api/v1/onboarding/complete":                  {Response: object(map[string]any{"status": str()})},
		"POST /api/v1/onboarding/setup": {Request: object(map[string]any{
			"workspace_name": str(), "crew_name": str(), "agent_name": str(), "cli_adapter": str(), "llm_provider": str(),
			"llm_model": str(), "credential_name": str(), "credential_value": str(), "crew_template_slug": str(),
			"pairing_mode": boolean(), "preferred_language": str(),
		}), Response: ref("FinalAdminPlatformOnboardingSetup")},
		"GET /api/v1/models":         {Response: object(map[string]any{"provider": str(), "source": str(), "models": array(ref("FinalAdminPlatformModel"))})},
		"GET /api/v1/models/catalog": {Response: object(map[string]any{"version": str(), "source": str(), "catalog": object(map[string]any{})})},
		"GET /api/v1/features/catalog": {Response: object(map[string]any{"features": array(object(map[string]any{
			"ref": str(), "name": str(), "description": str(), "category": str(), "icon": str(), "size_hint": str(), "publisher": str(), "tier": str(),
		}))})},
		"GET /api/v1/feature-flags":                {Response: array(ref("FinalAdminPlatformFeatureFlag"))},
		"POST /api/v1/feature-flags":               {Response: ref("FinalAdminPlatformFeatureFlag")},
		"PATCH /api/v1/feature-flags/{key}":        {Response: ref("FinalAdminPlatformFeatureFlag")},
		"PUT /api/v1/feature-flags/{key}/override": {Response: ref("FinalAdminPlatformFeatureOverride")},
		"GET /api/v1/instance/settings":            {Response: array(ref("FinalAdminPlatformInstanceSetting"))},
		"GET /api/v1/instance/settings/{key}":      {Response: ref("FinalAdminPlatformInstanceSetting")},
		"PUT /api/v1/instance/settings/{key}":      {Response: ref("FinalAdminPlatformInstanceSetting")},
		"POST /api/v1/oauth/initiate":              {Response: ref("FinalAdminPlatformOAuthInitiate")},
		"POST /api/v1/oauth/exchange":              {Response: ref("FinalAdminPlatformOAuthExchange")},
		"POST /api/v1/oauth/loopback":              {Response: ref("FinalAdminPlatformOAuthLoopback")},
		"POST /api/v1/oauth/discover":              {Response: ref("FinalAdminPlatformOAuthDiscovery")},
		"POST /api/v1/oauth/auto-connect":          {Response: ref("FinalAdminPlatformOAuthAutoConnect")},
		"GET /api/v1/oauth/callback":               {Response: str(), ResponseMedia: []string{"text/html"}},
	}
	return routes, components
}
