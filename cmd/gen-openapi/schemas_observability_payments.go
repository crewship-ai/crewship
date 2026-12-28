package main

// observabilityPaymentsSchemaCatalog contains the handler-audited contracts
// for the journal, cost, metrics, flags, presence, runtime and notification
// surfaces. It is intentionally a separate catalog so parallel schema work
// can be merged without editing another agent's domain files.
func observabilityPaymentsSchemaCatalog() map[string]DomainSchema {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	number := func() map[string]any { return map[string]any{"type": "number"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	dateTime := func() map[string]any { return map[string]any{"type": "string", "format": "date-time"} }
	nullableString := func() map[string]any { return map[string]any{"type": "string", "nullable": true} }
	object := func(properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": properties}
	}
	freeObject := func() map[string]any {
		return map[string]any{"type": "object", "additionalProperties": true}
	}
	stringMap := func() map[string]any {
		return map[string]any{"type": "object", "additionalProperties": str()}
	}
	array := func(item map[string]any) map[string]any {
		return map[string]any{"type": "array", "items": item}
	}

	journalEntry := object(map[string]any{
		"id": str(), "workspace_id": str(), "ts": dateTime(), "entry_type": str(),
		"severity": str(), "priority": str(), "actor_type": str(), "summary": str(),
		"crew_id": str(), "agent_id": str(), "mission_id": str(), "actor_id": str(),
		"trace_id": str(), "payload": freeObject(), "refs": stringMap(),
	})
	journalList := object(map[string]any{
		"entries": array(journalEntry), "next_cursor": str(), "count": integer(),
	})
	spendAgent := object(map[string]any{"date": str(), "crew_id": str(), "agent_id": str(), "cost_usd": number(), "call_count": integer()})
	spendRoutine := object(map[string]any{"date": str(), "pipeline_id": str(), "pipeline_slug": str(), "cost_usd": number(), "run_count": integer()})
	topJournalSpender := object(map[string]any{"kind": str(), "id": str(), "label": str(), "cost_usd": number()})
	journalSpend := object(map[string]any{
		"window": str(), "total_cost_usd": number(), "by_agent": array(spendAgent), "by_routine": array(spendRoutine),
		"top_routines": array(topJournalSpender), "top_runs": array(topJournalSpender), "truncated": boolean(),
	})
	paymasterRow := func(key string) map[string]any {
		return object(map[string]any{key: str(), "cost_usd": number(), "call_count": integer(), "input_tokens": integer(), "output_tokens": integer()})
	}
	missionSpend := object(map[string]any{"mission_id": str(), "cost_usd": number(), "call_count": integer(), "input_tokens": integer(), "output_tokens": integer(), "first_ts": dateTime(), "last_ts": dateTime()})
	topPaymaster := object(map[string]any{"scope_kind": str(), "scope_id": str(), "cost_usd": number(), "call_count": integer()})
	subscription := object(map[string]any{"credential_id": str(), "subscription_plan": str(), "provider": str(), "call_count": integer(), "input_tokens": integer(), "output_tokens": integer(), "last_ts": dateTime()})
	// Chain graph (GET /api/v1/chains/{anchor}). Flat node/edge lists rather
	// than a nested tree, because the underlying data is a graph: a run
	// reached from both its routine and its issue has two parents, and any
	// tree encoding would have to drop one of those edges.
	// occurred_at/ended_at/duration_ms are OMITTED, never zeroed, on a kind that
	// cannot answer: only run, assignment and inbox are events. issue, routine,
	// agent and automation are nouns whose created_at is a different fact from
	// "when this happened in this chain", so they send nothing — a zero
	// timestamp is 1970 and sorts to the top of every timeline. duration_ms is
	// nullable for the same reason chains[].duration_ms is: 0 means "finished
	// inside a millisecond", absent means "no span to measure".
	//
	// chain_origin is on run nodes only and names WHICH CHAIN the run belongs to
	// (pipeline_runs.chain_origin, the same value chains[].origin groups by). It
	// is carried because membership cannot be read off the graph's shape: the
	// walk reaches a run's routine, the routine reaches every run it ever had,
	// and a rule reaches every run it ever caused, so a sibling and a member
	// arrive over the same edge kinds. Absent on the other kinds and on runs
	// written before the column existed — see has_unrecorded_runs on the index
	// for that same era.
	chainNode := object(map[string]any{
		"id": str(), "kind": str(), "ref": str(), "key": str(), "label": str(),
		"status": str(), "depth": integer(), "chain_depth": integer(), "chain_origin": str(),
		"anchor":      boolean(),
		"occurred_at": dateTime(), "ended_at": dateTime(), "duration_ms": integer(),
		"partial": boolean(), "partial_reason": str(),
	})
	chainEdge := object(map[string]any{"from": str(), "to": str(), "kind": str()})
	// gaps names the links the schema does not carry, so a client can tell
	// "nothing is attached" apart from "we cannot see what is attached".
	chainGap := object(map[string]any{"from": str(), "to": str(), "reason": str()})
	chainGraph := object(map[string]any{
		"anchor": str(), "anchor_node": str(), "max_depth": integer(), "max_nodes": integer(),
		"nodes": array(chainNode), "edges": array(chainEdge),
		"truncated": boolean(), "truncated_by": str(), "gaps": array(chainGap),
	})
	// Chain index (GET /api/v1/chains). One row per chain run — a GROUP BY
	// over pipeline_runs.chain_origin — so a client can find a chain without
	// already holding an anchor. started_by_* is the root run's
	// triggered_via/triggered_by_id pair resolved into something human.
	//
	// issues/agents are the nouns that tell two runs of one routine apart, and
	// are capped per row (5); issue_count/agent_count are the uncapped totals,
	// so a client can render "+N more" rather than mistaking a cut list for the
	// whole story. duration_ms is nullable on purpose — null means "no span to
	// measure between", which 0 would misreport as "instant".
	chainIssueRef := object(map[string]any{
		"id": str(), "identifier": str(), "title": str(), "created": boolean(),
	})
	chainAgentRef := object(map[string]any{
		"id": str(), "slug": str(), "name": str(), "assignments": integer(),
	})
	chainSkillRef := object(map[string]any{
		"id": str(), "slug": str(), "name": str(), "uses": integer(),
	})
	chainSummary := object(map[string]any{
		"origin": str(), "started_by_kind": str(), "started_by_id": str(), "started_by_key": str(),
		"started_by": str(), "triggered_via": str(), "routine_id": str(), "routine_slug": str(),
		"runs": integer(), "max_chain_depth": integer(), "failed_runs": integer(), "failed": boolean(),
		// Non-terminal runs, split by whether anything moves without a person.
		// The timestamps cannot answer it: last_activity falls back to
		// started_at while a run is in flight.
		"running_runs": integer(), "waiting_runs": integer(),
		// Terminal outcomes besides failed (#2981): cancelled and interrupted
		// runs are neither failures nor finished work.
		"completed_runs": integer(), "cancelled_runs": integer(), "interrupted_runs": integer(),
		// What the chain is rooted in (#2989): "run" or "assignment" (agent
		// work outside any routine), and an assignment root's task.
		"kind": map[string]any{"type": "string", "enum": []string{"run", "assignment"}}, "task": str(),
		"first_activity": dateTime(), "last_activity": dateTime(),
		"duration_ms": map[string]any{"type": "integer", "nullable": true},
		"issues":      array(chainIssueRef), "issue_count": integer(),
		"agents": array(chainAgentRef), "agent_count": integer(),
		// Skills the chain's agents called inside their assignment windows
		// (ODCH-SK-14); capped per row (24), skill_count is the full total.
		"skills": array(chainSkillRef), "skill_count": integer(),
	})
	// has_unrecorded_runs is load-bearing the way truncated is on the walk:
	// runs from before the chain_origin column are absent from the index and
	// cannot be backfilled, and a client needs to tell that absence apart from
	// "nothing ever ran here".
	chainIndex := object(map[string]any{
		"chains": array(chainSummary), "count": integer(), "limit": integer(), "offset": integer(),
		"has_more": boolean(), "has_unrecorded_runs": boolean(),
	})
	flag := object(map[string]any{
		"id": str(), "key": str(), "description": nullableString(), "enabled": boolean(), "percentage": integer(),
		"created_at": dateTime(), "updated_at": dateTime(), "override_enabled": map[string]any{"type": "boolean", "nullable": true},
	})
	channel := object(map[string]any{
		"id": str(), "workspace_id": str(), "type": str(), "url": str(), "to": str(), "events": array(str()), "enabled": boolean(),
		"created_by": str(), "created_at": dateTime(), "provider": str(), "scope": str(), "owner_user_id": str(),
		"categories": array(str()), "min_priority": str(),
	})
	providerField := object(map[string]any{"key": str(), "label": str(), "type": str(), "required": boolean(), "secret": boolean(), "placeholder": str(), "help": str(), "help_url": str()})
	provider := object(map[string]any{"provider": str(), "scheme": str(), "label": str(), "blurb": str(), "category": str(), "fields": array(providerField), "enabled": boolean()})
	delivery := object(map[string]any{
		"id": str(), "workspace_id": str(), "channel_id": str(), "user_id": str(), "category": str(), "dedup_key": str(),
		"source_kind": str(), "source_id": str(), "title": str(), "status": str(), "error": str(), "attempts": integer(),
		"created_at": dateTime(), "updated_at": dateTime(), "sent_at": dateTime(),
	})
	prefCell := object(map[string]any{"category": str(), "channel_id": str(), "state": map[string]any{"type": "string", "enum": []string{"off", "immediate"}}})
	timeseriesBucket := object(map[string]any{"ts": dateTime(), "series": map[string]any{"type": "object", "additionalProperties": number()}})
	timeseries := object(map[string]any{
		"metric":   map[string]any{"type": "string", "enum": []string{"issues_closed", "cost_usd", "runs_count", "active_missions", "success_rate", "p95_duration_ms"}},
		"window":   map[string]any{"type": "string", "enum": []string{"24h", "7d", "30d"}},
		"bucket":   map[string]any{"type": "string", "enum": []string{"15m", "1h", "1d"}},
		"group_by": map[string]any{"type": "string", "enum": []string{"crew", "model", "status", "none"}},
		"buckets":  array(timeseriesBucket), "series_labels": stringMap(),
	})
	rosterRow := object(map[string]any{"agent_id": str(), "crew_id": str(), "status": str(), "since": dateTime(), "details": freeObject()})
	missionMetrics := object(map[string]any{
		"total_missions": integer(), "active_missions": integer(), "completed_24h": integer(), "failed_24h": integer(),
		"total_tokens_24h": integer(), "total_cost_24h": number(), "avg_completion_time_ms": integer(),
		"tasks_completed_24h": integer(), "tasks_failed_24h": integer(),
	})
	journalLookup := object(map[string]any{
		"crews":    array(object(map[string]any{"id": str(), "name": str(), "slug": str(), "icon": nullableString(), "color": nullableString()})),
		"agents":   array(object(map[string]any{"id": str(), "name": str(), "slug": str(), "crew_id": nullableString(), "avatar_seed": nullableString(), "avatar_style": nullableString()})),
		"missions": array(object(map[string]any{"id": str(), "title": str(), "status": str()})),
	})
	// `gaps` is the crew hardening controls the runtime will not honour
	// (#1672) — `control` names the control, `detail` says what breaks. Carried
	// on the `in_use` entry only, and omitted when there are none, which is
	// every runtime but podman below 5. Optional rather than an always-empty
	// array: a client that sees the key at all is looking at a real finding.
	runtimeGap := object(map[string]any{"control": str(), "detail": str()})
	runtime := object(map[string]any{
		"available": boolean(), "runtime": nullableString(), "version": nullableString(), "socket": nullableString(),
		"runtimes": array(object(map[string]any{
			"runtime": str(), "version": str(), "socket": str(), "in_use": boolean(),
			"gaps": array(runtimeGap),
		})),
		"install_links": stringMap(),
	})
	capacity := object(map[string]any{
		"enabled": boolean(), "limits": freeObject(), "in_flight_starts": integer(), "held": array(object(map[string]any{
			"crew_id": str(), "crew_slug": str(), "reason": str(), "detail": str(), "since": dateTime(), "waited_ms": integer(),
		})), "held_total": integer(), "host_signal_available": boolean(), "host_signal_error": str(), "host": freeObject(),
	})

	json := func(properties map[string]any) map[string]any { return object(properties) }
	ok := object(map[string]any{"ok": boolean()})
	return map[string]DomainSchema{
		"GET /api/v1/paymaster/credential-spend": {Response: map[string]any{
			"type": "object", "required": []string{"rows", "since", "until"},
			"properties": map[string]any{"rows": array(map[string]any{
				"type": "object", "required": []string{"credential_id", "cost_usd", "call_count", "input_tokens", "output_tokens", "last_ts"},
				"properties": map[string]any{"credential_id": str(), "cost_usd": number(), "call_count": integer(), "input_tokens": integer(), "output_tokens": integer(), "last_ts": dateTime()},
			}), "since": dateTime(), "until": dateTime()},
		}},

		"GET /api/v1/journal":                                {Response: journalList},
		"GET /api/v1/journal/stream":                         {Response: journalEntry, ResponseMedia: []string{"text/event-stream"}},
		"GET /api/v1/journal/count":                          {Response: object(map[string]any{"total": integer(), "capped": map[string]any{"type": "boolean"}})},
		"GET /api/v1/journal/{id}":                           {Response: journalEntry},
		"GET /api/v1/journal/lookup":                         {Response: journalLookup},
		"GET /api/v1/journal/spend":                          {Response: journalSpend},
		"POST /api/v1/journal/{id}/priority":                 {Request: json(map[string]any{"priority": str(), "reason": str()}), Response: ok},
		"GET /api/v1/paymaster/spend/by-crew":                {Response: object(map[string]any{"rows": array(paymasterRow("crew_id")), "since": dateTime(), "until": dateTime()})},
		"GET /api/v1/paymaster/spend/by-agent/{crewId}":      {Response: object(map[string]any{"rows": array(paymasterRow("agent_id")), "crew_id": str()})},
		"GET /api/v1/paymaster/spend/by-mission/{missionId}": {Response: object(map[string]any{"row": missionSpend, "mission_id": str()})},
		"GET /api/v1/paymaster/top-spenders":                 {Response: object(map[string]any{"rows": array(topPaymaster), "limit": integer(), "since": dateTime()})},
		"GET /api/v1/paymaster/subscriptions":                {Response: object(map[string]any{"rows": array(subscription), "since": dateTime(), "until": dateTime()})},
		"GET /api/v1/chains/{anchor}":                        {Response: chainGraph},
		"GET /api/v1/chains":                                 {Response: chainIndex},
		"GET /api/v1/metrics/timeseries":                     {Response: timeseries},
		"GET /api/v1/mission-metrics":                        {Response: missionMetrics},
		"GET /api/v1/feature-flags":                          {Response: array(flag)},
		"POST /api/v1/feature-flags":                         {Request: json(map[string]any{"key": str(), "description": nullableString(), "enabled": boolean(), "percentage": integer()}), Response: flag},
		"PATCH /api/v1/feature-flags/{key}":                  {Request: json(map[string]any{"description": nullableString(), "enabled": boolean(), "percentage": integer()}), Response: flag},
		"PUT /api/v1/feature-flags/{key}/override":           {Request: json(map[string]any{"enabled": boolean()}), Response: object(map[string]any{"key": str(), "enabled": boolean()})},
		"GET /api/v1/presence/roster":                        {Response: object(map[string]any{"rows": array(rosterRow), "count": integer()})},
		"GET /api/v1/system/runtime":                         {Response: runtime},
		"GET /api/v1/runtime/capacity":                       {Response: capacity},
		"GET /api/v1/notification-channels":                  {Response: object(map[string]any{"channels": array(channel)})},
		"POST /api/v1/notification-channels":                 {Request: json(map[string]any{"type": str(), "url": str(), "to": str(), "secret": str(), "events": array(str()), "provider": str(), "fields": stringMap(), "shoutrrr_url": str(), "personal": boolean(), "categories": array(str()), "min_priority": str()}), Response: object(map[string]any{"id": str(), "workspace_id": str(), "type": str(), "url": str(), "to": str(), "events": array(str()), "enabled": boolean(), "created_by": str(), "created_at": dateTime(), "provider": str(), "scope": str(), "owner_user_id": str(), "categories": array(str()), "min_priority": str(), "secret": str()})},
		"PATCH /api/v1/notification-channels/{id}":           {Request: json(map[string]any{"enabled": boolean(), "categories": array(str()), "min_priority": str(), "events": array(str())}), Response: object(map[string]any{"updated": str()})},
		"DELETE /api/v1/notification-channels/{id}":          {Response: object(map[string]any{"deleted": str()})},
		"GET /api/v1/notification-providers":                 {Response: object(map[string]any{"providers": array(provider), "categories": array(freeObject())})},
		"PATCH /api/v1/notification-providers/{provider}":    {Request: json(map[string]any{"enabled": boolean()}), Response: object(map[string]any{"provider": str(), "enabled": boolean()})},
		"GET /api/v1/notification-templates":                 {Response: object(map[string]any{"templates": array(object(map[string]any{"category": str(), "channel_id": str(), "title": str(), "body": str()}))})},
		"PUT /api/v1/notification-templates":                 {Request: json(map[string]any{"category": str(), "channel_id": str(), "title": str(), "body": str()}), Response: object(map[string]any{"category": str(), "channel_id": str(), "title": str(), "body": str()})},
		"GET /api/v1/notification-deliveries":                {Response: object(map[string]any{"deliveries": array(delivery)})},
		"GET /api/v1/me/notification-prefs":                  {Response: object(map[string]any{"cells": array(prefCell)})},
		"PUT /api/v1/me/notification-prefs":                  {Request: json(map[string]any{"cells": array(prefCell)}), Response: ok},
		"POST /api/v1/notification-channels/test":            {Request: json(map[string]any{"type": str(), "provider": str(), "fields": stringMap(), "shoutrrr_url": str(), "url": str(), "secret": str(), "to": str()}), Response: ok},
		"POST /api/v1/notification-channels/{id}/test":       {Response: object(map[string]any{"ok": boolean(), "channel_id": str()})},
	}
}
