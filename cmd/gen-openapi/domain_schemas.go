package main

// DomainSchemaMap returns the audited schemas for the execution-oriented API
// surface.  It is deliberately independent of route scanning: handlers often
// return maps or private DTOs, so deriving these shapes from Go reflection
// would document implementation details instead of the wire contract.
//
// The returned map is a fresh map and can be merged into an OpenAPI
// components.schemas map by callers which compose the generator.
func executionSchemaComponents() map[string]any {
	anyObject := map[string]any{"type": "object", "additionalProperties": true}
	stringMap := map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}
	anyMap := map[string]any{"type": "object", "additionalProperties": true}
	refOrString := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	arr := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	// Variadic `required`, matching schemas_core.go. Without it this file's
	// schemas cannot say which properties a response always carries, so a body
	// with every field renamed validates against them — see
	// docs/specs/response-shape-contract.md.
	obj := func(props map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	number := func() map[string]any { return map[string]any{"type": "number"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	timeString := func() map[string]any {
		return map[string]any{"type": "string", "format": "date-time"}
	}

	// pipeline.RunResult — what POST .../runs/{runId}/replay answers with, and
	// the body a dry run wraps. The required list is graded against the
	// struct's json tags by TestOpenAPIRequired_MatchesTheStructsOwnJSONTags.
	runResult := obj(map[string]any{
		"run_id": str(), "pipeline_id": str(), "pipeline_slug": str(),
		"status": map[string]any{"type": "string", "enum": []string{"COMPLETED", "FAILED", "CANCELLED", "DEDUPED", "WAITING", "DRY_RUN_OK"}},
		"output": str(), "step_outputs": stringMap, "would_execute": arr(refOrString("DryRunStep")),
		"duration_ms": integer(), "cost_usd": number(), "failed_at_step": str(),
		"error_message": str(), "deduped": boolean(), "waitpoint_token": str(), "current_step": str(),
	}, "run_id", "pipeline_id", "pipeline_slug", "status", "output", "step_outputs", "duration_ms") // cost_usd: OWNER/ADMIN only (#3590)
	// pipeline.DryRunStep: one planned step of a dry run.
	dryRunStep := obj(map[string]any{
		"step_id": str(), "step_type": str(), "would_call_agent": str(), "would_call_pipeline": str(),
		"would_pass": str(), "tier_adapter": str(), "tier_model": str(), "estimated_cost_usd": number(),
	}, "step_id", "step_type")
	// POST .../pipelines/{slug}/dry_run answers dryRunResponse: the RunResult
	// plus the planned manifest, null when the stored definition no longer
	// parses (pipelines_exec.go).
	dryRunResult := map[string]any{"allOf": []any{
		refOrString("RunResult"),
		obj(map[string]any{"manifest": map[string]any{"type": "object", "additionalProperties": true, "nullable": true}}, "manifest"),
	}}
	pipelineRun := obj(map[string]any{
		"id": str(), "workspace_id": str(), "pipeline_id": str(), "pipeline_slug": str(), "pipeline_name": str(),
		"status": str(), "mode": str(), "current_step_id": str(), "step_outputs": stringMap, "output": str(),
		"started_at": timeString(), "ended_at": timeString(), "error_message": str(), "failed_at_step": str(),
		"cost_usd": number(), "duration_ms": integer(), "triggered_via": str(), "triggered_by_id": str(),
		"idempotency_key": str(), "inputs": anyMap, "issue_identifier": str(), "metadata": anyMap,
		"is_replay": boolean(), "replay_of": str(), "tags": arr(str()), "warnings": arr(refOrString("RunWarning")),
		"sub_spans": map[string]any{"type": "object", "additionalProperties": arr(refOrString("AgentSubSpan"))},
		// outcome (§9.6, work package B6, #2349) — the routing decision, empty
		// for a non-terminal run or one that predates the column.
		"outcome": str(),
		// failure (#2560) — present only on a failed/interrupted run or a
		// FAILED outcome: the engine error classified into a kind with a
		// templated summary, plus which top-level steps kept an output and
		// which never ran. error_message / failed_at_step stay raw.
		"failure": refOrString("RunFailure"),
		// chain_origin (#3002) — the chain the run belongs to; the list
		// carries it so the Activity home can narrow to the rail's chains.
		"chain_origin": str(),
	})
	// A planned start is a different read shape: it has no confirmed start
	// timestamp or execution fields. Keep PipelineRun unchanged for run lists.
	acceptedPipelineRun := obj(map[string]any{
		"id": str(), "workspace_id": str(), "pipeline_id": str(), "pipeline_slug": str(),
		"status":     map[string]any{"type": "string", "enum": []string{"QUEUED", "FAILED", "EXPIRED", "CANCELLED"}},
		"pending_id": str(), "reason_code": str(),
	}, "id", "workspace_id", "pipeline_id", "pipeline_slug", "status", "pending_id", "reason_code")
	acceptedPipelineRun["additionalProperties"] = false
	pipelineRunDetail := map[string]any{"oneOf": []any{
		map[string]any{"allOf": []any{refOrString("PipelineRun"), map[string]any{"required": []string{"id", "workspace_id", "pipeline_id", "pipeline_slug", "status", "mode", "started_at"}}}},
		refOrString("AcceptedPipelineRun"),
	}}
	runFailure := obj(map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{
			"checker_rejected", "validation_failed", "transform_input", "timeout", "cancelled",
			"missing_credential", "missing_integration", "http_status", "script_exit", "cost_cap", "unknown"}},
		"step_id": str(), "step_name": str(), "summary": str(),
		"kept_step_ids": arr(str()), "not_done_step_ids": arr(str()),
	}, "kind", "step_id", "step_name", "summary", "kept_step_ids", "not_done_step_ids")
	runRecord := obj(map[string]any{
		"id": str(), "pipeline_id": str(), "pipeline_slug": str(), "status": str(), "mode": str(),
		"started_at": timeString(), "ended_at": timeString(), "current_step_id": str(), "output": str(),
		"cost_usd": number(), "duration_ms": integer(), "error_message": str(), "failed_at_step": str(),
		"error_fingerprint": str(), "triggered_via": str(), "triggered_by_id": str(), "idempotency_key": str(),
		// Composition provenance. chain_depth is always present (0 = a run
		// somebody started); the rest appear only when they apply, and
		// automation_* is how a rule-fired run is told apart from a cron —
		// both arrive with triggered_via="schedule".
		"chain_depth": integer(), "chain_origin": str(),
		"automation_id": str(), "automation_name": str(), "trigger_event_type": str(),
		// outcome (§9.6, work package B6, #2349) — NO_CHANGE | SUCCEEDED |
		// WORK_CREATED | PARTIAL | NEEDS_HUMAN | FAILED | CANCELLED, empty
		// for a non-terminal run or one that predates the column.
		"outcome": str(),
	})
	schedule := obj(map[string]any{
		"id": str(), "workspace_id": str(), "name": str(), "target_pipeline_id": str(), "target_pipeline_slug": str(),
		"target_pipeline_version": integer(),
		// effective_version / version_pinned (#2560): the version a fire
		// would run now — the pin, else the target's head, null when the
		// target is gone — and whether it comes from a pin.
		"effective_version": map[string]any{"type": "integer", "nullable": true}, "version_pinned": boolean(),
		"cron_expr": str(), "timezone": str(), "inputs": anyMap, "enabled": boolean(),
		"last_run_at": timeString(), "last_status": str(), "last_run_id": str(), "next_run_at": timeString(),
		"last_skip_reason": map[string]any{"type": "string", "readOnly": true, "enum": []string{"capacity", "catchup", "inactive", "busy"}, "description": "Cause recorded at the last skipped main occurrence; omitted when unknown (legacy) or after a non-skipped outcome. Not inferred from the routine's current lifecycle."},
		"wake_pipeline_id": str(), "wake_pipeline_slug": str(), "wake_inputs": anyMap, "wake_fail_closed": boolean(),
		"wake_check_count": integer(), "wake_fire_count": integer(), "last_wake_at": timeString(), "last_wake_status": str(),
		"catchup_policy": str(), "last_missed_count": integer(),
		"spread_seconds": integer(), "spread_offset_seconds": integer(), "next_occurrence_at": timeString(), "consecutive_failures": integer(),
		"max_consecutive_failures": integer(), "disabled_reason": str(), "activation_revision": str(), "created_at": timeString(), "updated_at": timeString(),
		// creator_kind / creator_user_id (#5339): who created or last saved
		// the schedule — "human" (with that user) or "agent"; omitted when
		// unknown (saved before it was recorded).
		"creator_kind": map[string]any{"type": "string", "enum": []string{"human", "agent"}}, "creator_user_id": str(),
		// artifact_access / stopped_reason (owner decision for #5356): with
		// artifact access on, whether the schedule's fires reach artifacts
		// now and why not; person-standing reasons only for the creator and
		// OWNER/ADMIN, creator_not_in_good_standing for everyone else;
		// routine_agent_authored (the routine an agent authored) for all.
		"artifact_access": map[string]any{"type": "string", "enum": []string{"active", "stopped"}},
		"stopped_reason":  map[string]any{"type": "string", "enum": []string{"routine_agent_authored", "agent_created", "creator_unknown", "changed_since_saved", "routine_runs_script", "creator_not_member", "creator_suspended", "creator_access_revoked", "creator_role", "creator_restricted", "creator_not_in_good_standing"}},
	})
	warning := obj(map[string]any{"stage": str(), "message": str(), "at": timeString()})
	span := obj(map[string]any{"seq": integer(), "kind": str(), "name": str(), "started_at": timeString(), "duration_ms": integer(), "status": str(), "detail": anyObject, "input": anyObject, "output": anyObject, "input_truncated": boolean(), "output_truncated": boolean()})
	stateEntry := obj(map[string]any{"key": str(), "value": str(), "updated_at": timeString(), "withheld": boolean()})
	stateBucket := obj(map[string]any{"schedule_id": str(), "entries": arr(refOrString("StateEntry"))})
	waitpoint := obj(map[string]any{"decision_form": obj(map[string]any{"fields": arr(map[string]any{"type": "object", "additionalProperties": true}), "actions": arr(obj(map[string]any{"id": str(), "label": str(), "approved": map[string]any{"type": "boolean"}}))}), "token": str(), "pipeline_run_id": str(), "step_id": str(), "kind": str(), "prompt": str(), "prompt_withheld": boolean(), "invoking_crew_id": str(), "timeout_at": timeString(), "created_at": timeString(), "callback_available": boolean()})
	// pipeline_runs_replay.go's replayOutcome: only source_run_id is
	// unconditional; the other three carry omitempty.
	replayOutcome := obj(map[string]any{"source_run_id": str(), "new_run_id": str(), "status": str(), "error": str()}, "source_run_id")
	failureGroup := obj(map[string]any{"fingerprint": str(), "count": integer(), "pipeline_slug": str(), "failed_at_step": str(), "sample_error": str(), "run_ids": arr(str())})
	activeRun := obj(map[string]any{"run_id": str(), "workspace_id": str(), "pipeline_id": str(), "pipeline_slug": str(), "status": str(), "concurrency_key": str(), "started_at": timeString(), "cancel_requested": boolean()})
	// SchedulePreview — B9 (#2362), §13.2 "When". Stateless: no schedule id,
	// just the cron/timezone/count that produced the occurrences.
	schedulePreview := obj(map[string]any{
		"cron_expr": str(), "timezone": str(), "occurrences": arr(timeString()),
		// phrase: the words the caller sent instead of a cron (ODCH-RT-15).
		"phrase": str(),
	})
	bulkReplayRequest := obj(map[string]any{"run_ids": arr(str()), "fingerprint": str(), "limit": integer()})
	stateWriteRequest := obj(map[string]any{"value": str(), "schedule_id": str()})
	// Appearance is a two-column write, so both fields are optional and an
	// explicit "" clears the stored value while an absent field keeps it —
	// the distinction the handler's pointer fields exist for.
	appearanceRequest := obj(map[string]any{
		"icon":  map[string]any{"type": "string", "maxLength": 64, "description": "Crew-icon name; \"\" clears it, omit to keep the stored value."},
		"color": map[string]any{"type": "string", "maxLength": 64, "description": "Gradient-palette id; \"\" clears it, omit to keep the stored value."},
	})
	// The success body is the re-read routine. The second branch is not
	// hypothetical: when the write lands but the re-read fails, the handler
	// deliberately answers 200 with just the two written values rather than
	// failing a change that already applied.
	appearanceRoutine := obj(map[string]any{
		"step_count": integer(),
		"id":         str(), "slug": str(), "name": str(), "description": str(), "dsl_version": str(),
		"definition_hash": str(), "ephemeral": boolean(), "workspace_visible": boolean(),
		"invocation_count": integer(), "last_invocation_status": str(), "last_invoked_at": timeString(),
		"icon": str(), "color": str(), "author_crew_id": str(), "author_agent_id": str(),
		"author_user_id": str(), "authored_via": str(), "status": str(),
		"integrations_required": arr(str()), "created_at": timeString(), "updated_at": timeString(),
	})
	appearanceResponse := map[string]any{"oneOf": []any{
		refOrString("PipelineAppearanceRoutine"),
		obj(map[string]any{"icon": str(), "color": str()}),
	}}
	accessDecision := obj(map[string]any{
		"state":  map[string]any{"type": "string", "enum": []string{"allowed", "conditional", "denied"}},
		"reason": str(),
	}, "state", "reason")
	accessActions := func(names ...string) map[string]any {
		props := make(map[string]any, len(names))
		for _, name := range names {
			props[name] = refOrString("AccessMeDecision")
		}
		return obj(props, names...)
	}

	return map[string]any{
		"AccessMeDecision":   accessDecision,
		"RoutineAccessMe":    obj(map[string]any{"routine": str(), "actions": accessActions("read", "run", "edit", "approve", "disable", "replay", "manage_schedules")}, "routine", "actions"),
		"CredentialAccessMe": obj(map[string]any{"credential_id": str(), "actions": accessActions("read", "edit", "rotate", "manage_bindings", "reveal", "delete", "lower_sensitivity")}, "credential_id", "actions"),
		"RunResult":          runResult, "DryRunStep": dryRunStep, "DryRunResult": dryRunResult, "PipelineRun": pipelineRun, "PipelineRunDetail": pipelineRunDetail, "AcceptedPipelineRun": acceptedPipelineRun, "RunFailure": runFailure, "PipelineRunList": obj(map[string]any{"rows": arr(refOrString("PipelineRun")), "count": integer(), "withheld": boolean()}), "ActiveRunList": arr(activeRun),
		"RunRecord": runRecord, "RunRecordList": arr(refOrString("RunRecord")), "PipelineRunTree": arr(obj(map[string]any{"id": str(), "parent_id": str(), "pipeline_slug": str(), "status": str(), "triggered_via": str(), "cost_usd": number()})),
		"RunLogEntry": obj(map[string]any{"ts": timeString(), "level": str(), "message": str(), "type": str()}), "RunLogList": arr(refOrString("RunLogEntry")),
		"Schedule": schedule, "ScheduleList": arr(refOrString("Schedule")), "SchedulePreview": schedulePreview, "RoutineState": obj(map[string]any{"slug": str(), "buckets": arr(refOrString("StateBucket"))}),
		"StateEntry": stateEntry, "StateBucket": stateBucket, "Waitpoint": waitpoint, "WaitpointList": arr(refOrString("Waitpoint")),
		"ReplayOutcome": replayOutcome, "BulkReplayResult": obj(map[string]any{"requested": integer(), "replayed": integer(), "results": arr(refOrString("ReplayOutcome"))}, "requested", "replayed", "results"),
		"FailureGroup": failureGroup, "FailureGroupList": obj(map[string]any{"groups": arr(refOrString("FailureGroup"))}), "RunWarning": warning, "AgentSubSpan": span,
		// The run, schedule, replay and waitpoint-approval request bodies are
		// owned by schemas_workflow_request_audit.go (Workflow…Request).
		"BulkReplayRequest": bulkReplayRequest, "StateWriteRequest": stateWriteRequest,
		"PipelineAppearanceRequest": appearanceRequest, "PipelineAppearanceRoutine": appearanceRoutine,
		"PipelineAppearanceResponse": appearanceResponse,
	}
}

// DomainResponseSchemas maps endpoint paths to the named response schema used
// by the execution API.  The keys include the HTTP method to distinguish read
// operations from their mutation counterparts.
func executionResponseSchemas() map[string]string {
	return map[string]string{
		"GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/access/me":   "RoutineAccessMe",
		"GET /api/v1/credentials/{credentialId}/access/me":                  "CredentialAccessMe",
		"GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/runs":        "RunRecordList",
		"GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run-records": "RunRecordList",
		"GET /api/v1/workspaces/{workspaceId}/pipelines/waitpoints":         "WaitpointList",
		"GET /api/v1/workspaces/{workspaceId}/pipeline-schedules":           "ScheduleList",
		"GET /api/v1/workspaces/{workspaceId}/pipeline-schedules/preview":   "SchedulePreview",
		"GET /api/v1/workspaces/{workspaceId}/pipelines/runs/active":        "ActiveRunList",
		"GET /api/v1/workspaces/{workspaceId}/pipeline-runs":                "PipelineRunList",
		"GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}":        "PipelineRunDetail",
		"GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/tree":   "PipelineRunTree",
		"GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/logs":   "RunLogList",
		"GET /api/v1/workspaces/{workspaceId}/pipelines/runs/errors":        "FailureGroupList",
		"GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/state":       "RoutineState",

		"PATCH /api/v1/workspaces/{workspaceId}/pipelines/{slug}/appearance": "PipelineAppearanceResponse",

		// Mutations that answer with an execution result rather than a
		// status envelope (pipelines_exec.go, pipeline_runs_replay.go).
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/dry_run":      "DryRunResult",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/runs/{runId}/replay": "RunResult",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/runs/bulk_replay":    "BulkReplayResult",
	}
}

// DomainRequestSchemas maps mutation endpoints to their JSON request schema.
func executionRequestSchemas() map[string]string {
	return map[string]string{
		"POST /api/v1/workspaces/{workspaceId}/pipelines/runs/bulk_replay":   "BulkReplayRequest",
		"PUT /api/v1/workspaces/{workspaceId}/pipelines/{slug}/state/{key}":  "StateWriteRequest",
		"PATCH /api/v1/workspaces/{workspaceId}/pipelines/{slug}/appearance": "PipelineAppearanceRequest",
	}
}
