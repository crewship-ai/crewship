package api

// Orchestration-domain routes — the heart of the app's day-to-day
// surface: missions, issues, projects, milestones,
// runs, journal, cartographer, paymaster, approvals, inbox, eval,
// queries (peer-to-peer + escalations + activity feed), assignments,
// proxy/files, MCP audit + registry, OAuth provider flows, and the
// agent-initiated port-expose capability.
//
// Several handlers (assign, queries, portExposeH) are also used by
// router_internal.go for the sidecar IPC counterparts; they are
// returned via orchestrationHandlers so the internal registrar can
// re-use the same instance.

import (
	"context"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/groupchat"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/moby/moby/client"
)

// orchestrationHandlers bundles the handlers constructed in
// registerOrchestrationRoutes that are also referenced by
// registerInternalRoutes. Keeping the bundle small (3 fields) avoids
// a parameter explosion on the internal registrar.
type orchestrationHandlers struct {
	assign      *AssignmentHandler
	queries     *QueryHandler
	portExposeH *PortExposeHandler
	// postRunTrigger is the sleep-time consolidator hook (PRD §8.1).
	// nil → no opportunistic firing, 6h cron stays as the safety net.
	// The internal registrar attaches this to InternalHandler so
	// UpdateRun can call it on every run.completed.
	postRunTrigger postRunTriggerHook
}

// registerOrchestrationRoutes wires the orchestration surface and
// returns the shared handlers required by registerInternalRoutes.
func (r *Router) registerOrchestrationRoutes() orchestrationHandlers {
	authed := r.authMw.RequireAuth
	wsCtx := r.authMw.RequireWorkspace
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/issue-mutation-outbox", authed(wsCtx(http.HandlerFunc(r.failedIssueMutationJobs))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/proposals", authed(wsCtx(http.HandlerFunc(r.chatProposals))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/proposals/{sourceId}", authed(wsCtx(http.HandlerFunc(r.chatProposalShow))))
	r.authedMut("PATCH", "/api/v1/chats/{chatId}/proposals/{sourceId}", roleInline, r.chatProposalMutate)
	r.authedMut("POST", "/api/v1/chats/{chatId}/proposals/{sourceId}/confirm", roleInline, r.chatProposalConfirm)
	r.authedMut("POST", "/api/v1/chats/{chatId}/proposals/{sourceId}/discard", roleInline, r.chatProposalDiscard)
	r.mux.Handle("GET /api/v1/chats/{chatId}/entity-refs", authed(wsCtx(http.HandlerFunc(r.chatEntityRefs))))
	// openapi: responses 200,401,403,404,503
	r.mux.Handle("GET /api/v1/chats/{chatId}/document-access", r.chatDocumentAccessIngress(authed(wsCtx(http.HandlerFunc(r.chatDocumentAccess)))))
	// Chat v5 P6: whether the Artifacts panel may say only the chat and the crew can open its items.
	r.mux.Handle("GET /api/v1/chats/{chatId}/artifacts-audience", authed(wsCtx(http.HandlerFunc(NewChatArtifactsAudienceHandler(r.db, r.logger).Audience))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/run-preflight", authed(wsCtx(http.HandlerFunc(r.chatRunPreflight))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/decisions", authed(wsCtx(http.HandlerFunc(r.chatDecisionList))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/decisions/{sourceType}/{sourceId}", authed(wsCtx(http.HandlerFunc(r.chatDecisionGet))))
	r.authedMut("POST", "/api/v1/chats/{chatId}/decisions/{sourceType}/{sourceId}/answer", roleInline, r.chatDecisionAnswer)
	r.mux.Handle("GET /api/v1/operations/{operationId}", authed(wsCtx(http.HandlerFunc(r.chatEntityOperation))))
	r.mux.Handle("GET /api/v1/issues/{identifier}/revision", authed(wsCtx(http.HandlerFunc(r.issueEntityRevision))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/issues/{identifier}/revision", authed(wsCtx(http.HandlerFunc(r.issueEntityRevision))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/run-profile", authed(wsCtx(http.HandlerFunc(r.restrictedRunProfile))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/restricted-cli-chats", roleSelf, r.createRestrictedCLIContext)
	r.authedMut("POST", "/api/v1/chats/{chatId}/restricted-run", roleSelf, r.restrictedTextRun)
	r.authedMut("POST", "/api/v1/chats/{chatId}/restricted-run/stop", roleSelf, r.restrictedRunStop)
	r.mux.Handle("GET /api/v1/chats/{chatId}/restricted-attempts", authed(wsCtx(http.HandlerFunc(r.restrictedOutcomes))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/restricted-files", authed(wsCtx(http.HandlerFunc(r.restrictedFiles))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/restricted-context", authed(wsCtx(http.HandlerFunc(r.restrictedContext))))
	r.authedMut("POST", "/api/v1/chats/{chatId}/restricted-memory", roleSelf, r.restrictedContext)
	r.authedMut("DELETE", "/api/v1/chats/{chatId}/restricted-memory/{entryId}", roleSelf, r.restrictedContext)
	r.mux.Handle("GET /api/v1/chats/{chatId}/restricted-files/{fileId}/download", authed(wsCtx(http.HandlerFunc(r.restrictedFiles))))
	r.authedMut("POST", "/api/v1/chats/{chatId}/restricted-cli-run", roleSelf, r.restrictedCLIRun)
	r.mux.Handle("GET /api/v1/chats/{chatId}/execution-profile", authed(wsCtx(http.HandlerFunc(r.executionProfile))))

	// openapi: responses 202,400,401,403,404,409,503
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/issues/{issueId}/private-preflight", roleSelf, r.restrictedIssuePreflight)
	r.mux.Handle("GET /api/v1/chats/{chatId}/project-input-options", authed(wsCtx(http.HandlerFunc(r.projectInputOptions))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/projects/{projectId}/files", authed(wsCtx(http.HandlerFunc(r.projectFiles))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/projects/{projectId}/files/{versionId}/download", authed(wsCtx(http.HandlerFunc(r.projectFiles))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/projects/{projectId}/files", roleCreate, r.projectFiles)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/projects/{projectId}/files/{fileId}", roleCreate, r.projectFiles)

	// Human conversations share workspace authentication and enforce their own
	// participant ACL in every store operation, independently of agent sessions.
	wch := NewWorkspaceConversationsHandler(groupchat.New(r.db).WithInboxEnabled(r.agentInboxFlags.Enabled), r.logger)
	wch.agentInboxEnabled = r.agentInboxFlags.Enabled
	wch.hub = r.hub
	// openapi: query offset:integer limit:integer
	r.mux.Handle("GET /api/v1/conversations", authed(wsCtx(http.HandlerFunc(wch.List))))
	r.mux.Handle("GET /api/v1/conversations/{conversationId}", authed(wsCtx(http.HandlerFunc(wch.Get))))
	// openapi: query after_sequence:integer before_sequence:integer limit:integer
	r.mux.Handle("GET /api/v1/conversations/{conversationId}/messages", authed(wsCtx(http.HandlerFunc(wch.Messages))))
	r.mux.Handle("GET /api/v1/conversations/{conversationId}/participants", authed(wsCtx(http.HandlerFunc(wch.Members))))
	r.mux.Handle("GET /api/v1/conversations/{conversationId}/agents", authed(wsCtx(http.HandlerFunc(wch.Agents))))
	r.mux.Handle("GET /api/v1/conversations/{conversationId}/agent-jobs", authed(wsCtx(http.HandlerFunc(wch.AgentJobs))))
	r.authedMut("POST", "/api/v1/conversations/{conversationId}/agents", roleSelf, wch.AddAgent)
	r.authedMut("DELETE", "/api/v1/conversations/{conversationId}/agents/{agentId}", roleSelf, wch.RemoveAgent)
	r.authedMut("POST", "/api/v1/conversations", roleSelf, wch.Create)
	r.authedMut("POST", "/api/v1/conversations/direct", roleSelf, wch.Direct)
	r.authedMut("POST", "/api/v1/conversations/{conversationId}/continue", roleSelf, wch.Continue)
	r.authedMut("POST", "/api/v1/conversations/{conversationId}/messages", roleSelf, wch.Send)
	r.authedMut("POST", "/api/v1/conversations/{conversationId}/read", roleSelf, wch.Read)
	r.authedMut("POST", "/api/v1/conversations/{conversationId}/mute", roleSelf, wch.Mute)
	r.mux.Handle("GET /api/v1/conversations/{conversationId}/activity", authed(wsCtx(http.HandlerFunc(wch.Activity))))
	r.authedMut("PUT", "/api/v1/conversations/{conversationId}/activity", roleSelf, wch.SetActivity)
	r.authedMut("POST", "/api/v1/conversations/{conversationId}/participants", roleSelf, wch.AddMember)
	r.authedMut("DELETE", "/api/v1/conversations/{conversationId}/participants/{userId}", roleSelf, wch.RemoveMember)

	// Missions
	var missionEngineForPublic *orchestrator.MissionEngine
	if r.missionCallback != nil {
		if mc, ok := r.missionCallback.(*orchestrator.MissionEngine); ok {
			missionEngineForPublic = mc
		}
	}
	missions := NewMissionHandler(r.db, r.hub, missionEngineForPublic, r.logger)
	missions.SetStoragePath(r.storagePath)
	missions.SetContainer(r.keeperContainer)
	// Paging goes through parsePagination, which the body scan cannot see.
	// openapi: query include_tasks:string limit:integer offset:integer q:string status:string
	r.mux.Handle("GET /api/v1/missions", authed(wsCtx(http.HandlerFunc(missions.ListAll))))
	r.mux.Handle("GET /api/v1/mission-metrics", authed(wsCtx(http.HandlerFunc(missions.Metrics))))
	metricsH := NewMetricsHandler(r.db, r.logger)
	// #1844 + #1824. parseTimeseriesParams (metrics_handler.go) reads all four
	// and 400s on an absent ?metric — an empty string is not in validMetrics —
	// which TestMetricsTimeseries_ParamValidation/"missing metric" pins. window,
	// bucket and group_by each default, so only metric carries the `!`.
	// openapi: query metric:string! window:string bucket:string group_by:string
	r.mux.Handle("GET /api/v1/metrics/timeseries", authed(wsCtx(http.HandlerFunc(metricsH.Timeseries))))
	// openapi: query limit:integer offset:integer q:string status:string
	r.mux.Handle("GET /api/v1/crews/{crewId}/missions", authed(wsCtx(http.HandlerFunc(missions.List))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/missions", roleCreate, missions.Create)
	r.mux.Handle("GET /api/v1/crews/{crewId}/missions/{missionId}", authed(wsCtx(http.HandlerFunc(missions.Get))))
	r.authedMut("PATCH", "/api/v1/crews/{crewId}/missions/{missionId}", roleCreate, missions.Update)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/missions/{missionId}", roleCreate, missions.Delete)
	r.authedMut("POST", "/api/v1/crews/{crewId}/missions/{missionId}/start", roleCreate, missions.Start)
	r.authedMut("POST", "/api/v1/crews/{crewId}/missions/{missionId}/restart", roleCreate, missions.Restart)
	r.authedMut("POST", "/api/v1/crews/{crewId}/missions/{missionId}/resume", roleCreate, missions.Resume)
	r.authedMut("POST", "/api/v1/crews/{crewId}/missions/{missionId}/clone", roleCreate, missions.Clone)
	r.authedMut("POST", "/api/v1/crews/{crewId}/missions/{missionId}/tasks", roleCreate, missions.CreateTask)
	r.authedMut("PATCH", "/api/v1/crews/{crewId}/missions/{missionId}/tasks/{taskId}", roleCreate, missions.UpdateTask)

	// Issues (Linear-like issue tracker)
	var issueStarter MissionStarter
	if missionEngineForPublic != nil {
		issueStarter = missionEngineForPublic
	}
	issues := NewIssueHandler(r.db, r.hub, issueStarter, r.logger)
	issues.agentInboxEnabled = r.agentInboxFlags.Enabled
	r.issueMutationHandler = issues
	issues.routines = r.PipelinesHandler
	issues.SetJournal(r.Journal())
	issues.SetStoragePath(r.storagePath)
	issues.SetContainer(r.keeperContainer)
	// Paging and the search alias go through helpers the body scan cannot see.
	// openapi: query assignee_id:string crew_id:string label:string limit:integer mission_type:string offset:integer priority:string project_id:string q:string search:string sort:string status:string
	r.mux.Handle("GET /api/v1/issues", authed(wsCtx(http.HandlerFunc(issues.List))))
	r.mux.Handle("GET /api/v1/issues/{identifier}", authed(wsCtx(http.HandlerFunc(issues.GetByIdentifier))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues", roleInline, issues.Create)
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}", authed(wsCtx(http.HandlerFunc(issues.Get))))
	r.authedMut("PATCH", "/api/v1/crews/{crewId}/issues/{identifier}", roleCreate, issues.Update)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/issues/{identifier}", roleCreate, issues.Delete)
	// Work delegates to workAs (issue_handler_work.go), which writes every
	// status but the 401 — out of the body scan's reach.
	// openapi: responses 400,404,409,500
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/work", roleCreate, issues.Work)
	r.authedMut("PUT", "/api/v1/crews/{crewId}/issues/{identifier}/review-policy", roleCreate, issues.ReviewPolicy)
	// An issue bound to a routine runs it instead of the mission engine
	// (#2448): 202 with the run id, 422 for a missing required routine
	// input, 503 when routine execution is unavailable. All three are
	// written in startBoundRoutine (issue_routine_start.go), out of the
	// body scan's reach.
	// openapi: responses 202,422,503
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/start", roleCreate, issues.Start)
	// openapi: query hard:boolean
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/stop", roleCreate, issues.Stop)
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/review", roleCreate, issues.Review)
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/activity", authed(wsCtx(http.HandlerFunc(issues.ListActivity))))
	// openapi: query limit:integer offset:integer
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/runs", authed(wsCtx(http.HandlerFunc(issues.ListRuns))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/runs/{runId}/result", authed(wsCtx(http.HandlerFunc(issues.RunResult))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/sessions", authed(wsCtx(http.HandlerFunc(issues.ListSessions))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/sessions/{sessionId}/checkpoints", authed(wsCtx(http.HandlerFunc(issues.ListCheckpoints))))
	// B11 (§9.1/§14.1, #2368): the ordered event log a client's gap
	// detector resyncs through (F43) — after_seq=0 is the full history.
	// openapi: query after_seq:integer
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/events", authed(wsCtx(http.HandlerFunc(issues.ListEvents))))
	// Labels
	r.mux.Handle("GET /api/v1/labels", authed(wsCtx(http.HandlerFunc(issues.ListLabels))))
	r.authedMut("POST", "/api/v1/labels", roleCreate, issues.CreateLabel)
	r.authedMut("PATCH", "/api/v1/labels/{labelId}", roleManage, issues.UpdateLabel)
	r.authedMut("DELETE", "/api/v1/labels/{labelId}", roleManage, issues.DeleteLabel)
	// Issue Comments
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/comments", authed(wsCtx(http.HandlerFunc(issues.ListComments))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/comments", roleCreate, issues.CreateComment)
	// Issue code links (link-first Git integration — a pasted PR/MR URL,
	// fetched through the provider API with a stored credential). Deliberately
	// nested under the crew/issue path like comments and relations, so it
	// inherits the same `crews:write` route scope instead of needing a new
	// entry in scopeForRoute.
	codeLinks := NewCodeLinkHandler(r.db, r.hub, r.logger)
	codeLinks.SetJournal(r.Journal())
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/code-links", authed(wsCtx(http.HandlerFunc(codeLinks.List))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/code-links", roleCreate, codeLinks.Attach)
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/code-links/{linkId}/refresh", roleCreate, codeLinks.Refresh)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/issues/{identifier}/code-links/{linkId}", roleCreate, codeLinks.Delete)

	// Issue attachments (#1768 item 7). Nested under the crew/issue path for the
	// same reason code links are — it inherits `crews:write` rather than needing
	// a new route scope. The handler is retained on the Router so the INTERNAL
	// (agent) twin registered in router_internal.go shares this instance: both
	// doors must write through one attachBytes, or the type allowlist and the
	// content addressing are only true of whichever door someone remembered.
	attachments := NewAttachmentHandler(r.db, r.hub, r.logger)
	attachments.SetJournal(r.Journal())
	attachments.SetStoragePath(r.storagePath)
	r.attachmentHandler = attachments
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/attachments", authed(wsCtx(http.HandlerFunc(attachments.List))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/attachments", roleCreate, attachments.Upload)
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/attachments/{attachmentId}", authed(wsCtx(http.HandlerFunc(attachments.Download))))
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/issues/{identifier}/attachments/{attachmentId}", roleCreate, attachments.Delete)

	// Issue Relations
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/relations", authed(wsCtx(http.HandlerFunc(issues.ListRelations))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/issues/{identifier}/relations", roleCreate, issues.CreateRelation)
	r.authedMut("DELETE", "/api/v1/relations/{relationId}", roleCreate, issues.DeleteRelation)
	// Projects
	projects := NewProjectHandler(r.db, r.hub, r.logger)
	r.mux.Handle("GET /api/v1/projects", authed(wsCtx(http.HandlerFunc(projects.List))))
	r.authedMut("POST", "/api/v1/projects", roleCreate, projects.Create)
	r.mux.Handle("GET /api/v1/projects/{projectId}", authed(wsCtx(http.HandlerFunc(projects.Get))))
	r.authedMut("PATCH", "/api/v1/projects/{projectId}", roleCreate, projects.Update)
	r.authedMut("DELETE", "/api/v1/projects/{projectId}", roleManage, projects.Delete)
	r.mux.Handle("GET /api/v1/projects/{projectId}/stats", authed(wsCtx(http.HandlerFunc(projects.Stats))))

	// Milestones
	milestones := NewMilestoneHandler(r.db, r.hub, r.logger)
	r.mux.Handle("GET /api/v1/projects/{projectId}/milestones", authed(wsCtx(http.HandlerFunc(milestones.List))))
	r.authedMut("POST", "/api/v1/projects/{projectId}/milestones", roleCreate, milestones.Create)
	r.authedMut("PATCH", "/api/v1/milestones/{milestoneId}", roleCreate, milestones.Update)
	r.authedMut("DELETE", "/api/v1/milestones/{milestoneId}", roleManage, milestones.Delete)
	// Saved Views
	savedViews := NewSavedViewHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/saved-views", authed(wsCtx(http.HandlerFunc(savedViews.List))))
	r.authedMut("POST", "/api/v1/saved-views", roleCreate, savedViews.Create)
	r.authedMut("PATCH", "/api/v1/saved-views/{viewId}", roleCreate, savedViews.Update)
	r.authedMut("DELETE", "/api/v1/saved-views/{viewId}", roleSelf, savedViews.Delete)
	// Recurring Issues
	recurringIssues := NewRecurringIssueHandler(r.db, r.hub, r.logger)
	r.mux.Handle("GET /api/v1/recurring-issues", authed(wsCtx(http.HandlerFunc(recurringIssues.List))))
	r.authedMut("POST", "/api/v1/recurring-issues", roleCreate, recurringIssues.Create)
	r.authedMut("PATCH", "/api/v1/recurring-issues/{recurringId}", roleCreate, recurringIssues.Update)
	r.authedMut("DELETE", "/api/v1/recurring-issues/{recurringId}", roleManage, recurringIssues.Delete)
	// Triage Rules
	triage := NewTriageHandler(r.db, r.hub, r.logger)
	r.mux.Handle("GET /api/v1/triage-rules", authed(wsCtx(http.HandlerFunc(triage.ListRules))))
	r.authedMut("POST", "/api/v1/triage-rules", roleCreate, triage.CreateRule)
	r.authedMut("PATCH", "/api/v1/triage-rules/{ruleId}", roleCreate, triage.UpdateRule)
	r.authedMut("DELETE", "/api/v1/triage-rules/{ruleId}", roleManage, triage.DeleteRule)
	r.authedMut("POST", "/api/v1/triage/process", roleCreate, triage.Process)
	// Workflow Templates (custom issue status flows). SPEC-2: new in this PR.
	wt := NewWorkflowTemplateHandler(r.db, r.hub, r.logger)
	r.mux.Handle("GET /api/v1/workflow-templates", authed(wsCtx(http.HandlerFunc(wt.List))))
	r.authedMut("POST", "/api/v1/workflow-templates", roleCreate, wt.Create)
	r.mux.Handle("GET /api/v1/workflow-templates/{id}", authed(wsCtx(http.HandlerFunc(wt.Get))))
	r.authedMut("PATCH", "/api/v1/workflow-templates/{id}", roleCreate, wt.Update)
	r.authedMut("DELETE", "/api/v1/workflow-templates/{id}", roleCreate, wt.Delete)
	// Feature Flags (instance-default + per-workspace override). SPEC-2: new in this PR.
	ff := NewFeatureFlagHandler(r.db, r.hub, r.logger)
	ff.agentInboxFlags = &r.agentInboxFlags
	r.mux.Handle("GET /api/v1/feature-flags", authed(wsCtx(http.HandlerFunc(ff.List))))
	r.authedInstanceMut("POST", "/api/v1/feature-flags", ff.Create)
	r.authedInstanceMut("PATCH", "/api/v1/feature-flags/{key}", ff.Update)
	r.authedInstanceMut("DELETE", "/api/v1/feature-flags/{key}", ff.Delete)
	r.authedMut("PUT", "/api/v1/feature-flags/{key}/override", roleManage, ff.UpsertOverride)
	r.authedMut("DELETE", "/api/v1/feature-flags/{key}/override", roleManage, ff.DeleteOverride)
	// Instance Settings (instance-wide key/value config). Reads and writes are
	// for instance admins only: a workspace role, OWNER included, opens
	// neither, and an instance admin needs no workspace for either.
	inst := NewInstanceSettingsHandler(r.db, r.hub, r.logger)
	r.authedInstanceMut("GET", "/api/v1/instance/settings", inst.List)
	r.authedInstanceMut("GET", "/api/v1/instance/settings/{key}", inst.Get)
	r.authedInstanceMut("PUT", "/api/v1/instance/settings/{key}", inst.Put)
	r.authedInstanceMut("DELETE", "/api/v1/instance/settings/{key}", inst.Delete)
	// Runtime capacity: what host admission control is holding, and why
	// (#1668). Instance-scoped and read-only — the host is a property of the
	// instance, not of a workspace. Authenticated but not admin-gated: any
	// user whose run is being held needs to be able to see that it is being
	// held rather than hung.
	cap := NewRuntimeCapacityHandler(r.admission)
	r.mux.Handle("GET /api/v1/runtime/capacity", authed(http.HandlerFunc(cap.Get)))

	// Issue Bulk Operations
	r.authedMut("PATCH", "/api/v1/issues/bulk", roleCreate, issues.BulkUpdate)
	// Issue Sub-issues
	r.mux.Handle("GET /api/v1/crews/{crewId}/issues/{identifier}/subtasks", authed(wsCtx(http.HandlerFunc(issues.ListSubIssues))))

	// Runs (require workspace context)
	runs := NewRunHandler(r.db, r.logger)
	// openapi: query limit:integer
	r.mux.Handle("GET /api/v1/runs", authed(wsCtx(http.HandlerFunc(runs.List))))
	// Fleet operations aggregate. Registered as a literal path so Go's mux
	// prefers it over the {id} wildcard below (literal wins over pattern).
	r.mux.Handle("GET /api/v1/runs/insights", authed(wsCtx(http.HandlerFunc(runs.Insights))))
	r.mux.Handle("GET /api/v1/runs/{id}", authed(wsCtx(http.HandlerFunc(runs.Get))))

	// Crew Journal: workspace-wide event stream. Reads only — writes are
	// internal via journal.Writer emits from handlers across the codebase.
	jh := NewJournalHandler(r.db, r.logger, r.Journal())
	// #1844. List, Stream and Count parse their filters in parseJournalQuery
	// (journal_handler.go), so the generator's handler-body scan sees none of
	// them and these three operations documented no query string at all. The
	// annotation is the declared escape hatch for a delegated parser.
	// openapi: query actor_type:string agent_id:string agent_ids:string crew_id:string crew_ids:string cursor:string entry_type:string exclude_entry_type:string limit:integer mission_id:string priority:string q:string run_id:string severity:string since:string trace_id:string until:string
	r.mux.Handle("GET /api/v1/journal", authed(wsCtx(http.HandlerFunc(jh.List))))
	// openapi: query actor_type:string agent_id:string agent_ids:string crew_id:string crew_ids:string cursor:string entry_type:string exclude_entry_type:string limit:integer mission_id:string priority:string q:string run_id:string severity:string since:string trace_id:string until:string
	r.mux.Handle("GET /api/v1/journal/stream", authed(wsCtx(http.HandlerFunc(jh.Stream))))
	// Count parses the same grammar off a clone with ?limit and ?cursor
	// deleted, so neither is declared here — the handler body's own reads
	// (rawQ.Has) still document them as accepted-and-ignored.
	// openapi: query actor_type:string agent_id:string agent_ids:string crew_id:string crew_ids:string entry_type:string exclude_entry_type:string mission_id:string priority:string q:string run_id:string severity:string since:string trace_id:string until:string
	r.mux.Handle("GET /api/v1/journal/count", authed(wsCtx(http.HandlerFunc(jh.Count))))
	// Cost rollup (#1404) — literal path, must be registered before the
	// {id} wildcard below (same "literal wins over pattern" ordering
	// convention as runs.Insights above).
	r.mux.Handle("GET /api/v1/journal/spend", authed(wsCtx(http.HandlerFunc(jh.Spend))))
	// Single-entry GET — needed by deep-links from the timeline (e.g. a
	// shared URL pointing at one keeper.decision row) and by the CLI's
	// `journal get <id>`. Workspace-scoped; cross-tenant IDs return 404
	// with the same shape as "not found".
	r.mux.Handle("GET /api/v1/journal/{id}", authed(wsCtx(http.HandlerFunc(jh.Get))))
	r.authedMut("POST", "/api/v1/journal/{id}/priority", roleManage, jh.SetPriority)
	// Lookup table for journal-card enrichment (crew/agent/mission names
	// + crew icons & palette colors). Frontend fetches once on mount;
	// per-entry rendering reads from the cached map instead of running
	// a JOIN on every list/stream request.
	jlh := NewJournalLookupHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/journal/lookup", authed(wsCtx(http.HandlerFunc(jlh.Get))))

	// Cartographer: mission checkpoint / restore / fork API. The package
	// owns the row writes + journal emits; this handler is the HTTP
	// surface for the /missions/[id]/timeline UI.
	ch := NewCartographerHandler(r.db, r.logger)
	ch.SetJournal(r.Journal())
	// openapi: query limit:integer
	r.mux.Handle("GET /api/v1/missions/{missionId}/checkpoints", authed(wsCtx(http.HandlerFunc(ch.List))))
	r.authedMut("POST", "/api/v1/missions/{missionId}/checkpoints", roleCreate, ch.Create)
	r.mux.Handle("GET /api/v1/checkpoints/{id}", authed(wsCtx(http.HandlerFunc(ch.Get))))
	r.authedMut("POST", "/api/v1/checkpoints/{id}/restore", roleCreate, ch.Restore)
	r.authedMut("POST", "/api/v1/checkpoints/{id}/fork", roleCreate, ch.Fork)
	r.authedMut("DELETE", "/api/v1/checkpoints/{id}", roleCreate, ch.Delete)

	// Automations: workspace rules that turn a journal event into a deferred
	// routine run (internal/automation). Reads are any authenticated member —
	// "what fires in this workspace" is not a secret and is the first thing
	// someone debugging an unexpected run needs. Writes are ADMIN+
	// (roleManage): creating one grants AUTONOMOUS routine execution across
	// the workspace on events the author may never produce themselves, which
	// is an administration capability rather than a create-a-resource one.
	//
	// Registered through a local `auh` rather than r.automations directly:
	// cmd/gen-openapi resolves a handler's concrete type from the
	// `name := NewXxx(...)` declaration beside the registration, and without
	// one it falls back to merging the query parameters of EVERY method of
	// that name in the package — 5.5k lines of spurious spec for four routes.
	auh := NewAutomationHandler(r.db, r.logger)
	r.automations = auh
	r.mux.Handle("GET /api/v1/automations", authed(wsCtx(http.HandlerFunc(auh.List))))
	r.authedMut("POST", "/api/v1/automations", roleManage, auh.Create)
	// Read-only: it replays entries already written and never enqueues a
	// run, so it is a create-level permission rather than manage.
	r.authedMut("POST", "/api/v1/automations/preview", roleCreate, auh.PreviewMatch)
	r.authedMut("PATCH", "/api/v1/automations/{id}", roleManage, auh.Patch)
	r.authedMut("DELETE", "/api/v1/automations/{id}", roleManage, auh.Delete)

	// Notification channels: outbound e-mail / signed-webhook / shoutrrr
	// (Slack, Discord, Telegram) delivery targets (#850, widened by
	// #1412). A WORKSPACE-scoped channel write requires MANAGER+ — TIGHTENED
	// from roleCreate to roleManage by #1412 (a MEMBER could previously
	// stand up a workspace-wide delivery target); a PERSONAL channel
	// (personal=true in the body) is self-service, gated by ownership
	// instead. Both cases share one route so the handler runs a layered
	// gate — hence roleInline (see NotifyChannelHandler.authorizeChannelWrite)
	// rather than a single declared role. The mailer is resolved from env
	// (RESEND_*) here, mirroring the recovery handler; an email channel is
	// rejected at create when no transport is wired.
	nch := NewNotifyChannelHandler(r.db, mailer.NewFromEnv(), r.logger)
	r.mux.Handle("GET /api/v1/notification-channels", authed(wsCtx(http.HandlerFunc(nch.List))))
	r.authedMut("POST", "/api/v1/notification-channels", roleInline, nch.Create)
	r.authedMut("PATCH", "/api/v1/notification-channels/{id}", roleInline, nch.Patch)
	r.authedMut("DELETE", "/api/v1/notification-channels/{id}", roleInline, nch.Delete)
	r.authedMut("POST", "/api/v1/notification-channels/{id}/test", roleInline, nch.Test)
	// Test an UNSAVED draft. Without it the first time anyone learns whether
	// their webhook URL is right is after they have already committed it.
	// roleInline: the handler's own bar is "authenticated member", matching
	// personal-channel creation — see TestDraft's doc comment.
	r.authedMut("POST", "/api/v1/notification-channels/test", roleInline, nch.TestDraft)

	// Agent pairing: which agents may post to a channel of their own accord.
	// roleInline because the authority mirrors editing the channel itself —
	// MANAGER+ for a workspace channel, ownership for a personal one — and
	// only the handler can tell which it is looking at.
	nca := NewNotifyChannelAgentsHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/notification-channels/{id}/agents", authed(wsCtx(http.HandlerFunc(nca.List))))
	// The mirror: what can THIS agent reach? Same read bar as the line above —
	// the response says that a channel exists and of what kind, never where it
	// points, so it carries no more than the channel-side view already does.
	anc := NewAgentNotifyChannelsHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/agents/{agentId}/notification-channels", authed(wsCtx(http.HandlerFunc(anc.List))))
	r.authedMut("POST", "/api/v1/notification-channels/{id}/agents", roleInline, nca.Allow)
	r.authedMut("DELETE", "/api/v1/notification-channels/{id}/agents/{agentId}", roleInline, nca.Deny)

	// Providers registry (#1412): which shoutrrr providers this instance
	// supports and which are admin-enabled. Read is any authenticated
	// member (roleSelf — informational, no secrets); the enable/disable
	// toggle is ADMIN/OWNER (roleManage).
	nph := NewNotifyProvidersHandler(r.db, r.logger)
	// The list is instance-wide: an instance admin may read it with no
	// workspace (Admin › Notifications); a member still reads it in theirs.
	r.mux.Handle("GET /api/v1/notification-providers", authed(r.adminWorkspace(true, http.HandlerFunc(nph.List))))
	r.authedInstanceMut("PATCH", "/api/v1/notification-providers/{provider}", nph.Patch)

	// Per-user category x channel preference matrix (#1412). Self-scoped:
	// every member manages their OWN matrix; the workspace is still in
	// context because categories are workspace-relative (a channel from
	// another workspace can never appear in the response).
	nprH := NewNotifyPrefsHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/me/notification-prefs", authed(wsCtx(http.HandlerFunc(nprH.Get))))
	r.authedMut("PUT", "/api/v1/me/notification-prefs", roleSelf, nprH.Put)

	// Per-category message templates: what the notifications Crewship
	// generates itself say. ADMIN+, unlike the preference matrix above — a
	// preference is "do I want to hear about this", a template is "what
	// everyone sees", so one person's rewording reaches every recipient.
	ntplH := NewNotifyTemplateHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/notification-templates", authed(wsCtx(http.HandlerFunc(ntplH.List))))
	r.authedMut("PUT", "/api/v1/notification-templates", roleManage, ntplH.Put)
	r.authedMut("DELETE", "/api/v1/notification-templates", roleManage, ntplH.Delete)

	// Delivery log (#1412) — read-only outbox history backing "why didn't
	// my notification arrive?" Admin-only: the log spans every user's
	// deliveries in the workspace, not just the caller's own. Enforced
	// in-handler (NotifyDeliveriesHandler.List) since authedMut only
	// declares roles for mutation routes.
	ndH := NewNotifyDeliveriesHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/notification-deliveries", authed(wsCtx(http.HandlerFunc(ndH.List))))

	// Paymaster: cost + budget read endpoints backed by the cost_ledger
	// rollup queries. Writes to the ledger happen inside the LLM
	// middleware chain, not through this handler.
	ph := NewPaymasterHandler(r.db, r.logger)
	// #1844. The windowing params are parsed in parseWindow (paymaster_handler.go),
	// one call below the handler's first line, so the body scan never sees them
	// and ?range — the one the dashboard actually sends — was documented on no
	// operation anywhere in the spec.
	// openapi: query range:string since:string until:string
	r.mux.Handle("GET /api/v1/paymaster/spend/by-crew", authed(wsCtx(http.HandlerFunc(ph.SpendByCrew))))
	// openapi: query range:string since:string until:string
	r.mux.Handle("GET /api/v1/paymaster/spend/by-agent/{crewId}", authed(wsCtx(http.HandlerFunc(ph.SpendByAgent))))
	// SpendByMission takes no window at all — it reports one mission's total.
	r.mux.Handle("GET /api/v1/paymaster/spend/by-mission/{missionId}", authed(wsCtx(http.HandlerFunc(ph.SpendByMission))))
	// TopSpenders discards parseWindow's second return (`since, _ :=`), so
	// ?until is parsed and then ignored. Declaring it would advertise a filter
	// that does not filter. parsePagination supplies ?limit; its offset
	// result is also discarded, so only limit is declared here.
	// openapi: query range:string since:string limit:integer
	r.mux.Handle("GET /api/v1/paymaster/top-spenders", authed(wsCtx(http.HandlerFunc(ph.TopSpenders))))
	// openapi: query range:string since:string until:string
	r.mux.Handle("GET /api/v1/paymaster/subscriptions", authed(wsCtx(http.HandlerFunc(ph.SubscriptionUsage))))
	// openapi: query range:string since:string until:string
	r.mux.Handle("GET /api/v1/paymaster/credential-spend", authed(wsCtx(http.HandlerFunc(ph.CredentialSpend))))

	// Chains: the causal graph around one anchor (issue identifier, issue id,
	// run id, routine id or slug, assignment id, inbox item id) in a single
	// call. One route, not one per anchor type — a client asking "why did
	// this run happen" and one asking "what did this issue set off" want the
	// same connected component from different ends, and two routes would
	// duplicate the traversal and let it drift. Read-only; every query inside
	// internal/chain carries the workspace from wsCtx.
	// openapi: query depth:integer limit:integer; responses 200,400,401,403,404,500
	chainH := NewChainHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/chains/{anchor}", authed(wsCtx(http.HandlerFunc(chainH.Get))))

	chainsListH := NewChainsListHandler(r.db, r.logger)
	// The index the walk above cannot be: one row per chain run, newest
	// first, so a client can ask "what workflows ran here" without already
	// knowing an anchor. A GROUP BY over pipeline_runs.chain_origin rather
	// than a traversal — every row's origin is a valid anchor for the walk,
	// which is how the list and the graph stay one feature.
	//
	// The paging goes through parsePagination (helpers.go), which the spec
	// generator cannot see into, so ?limit/?offset are declared here — same
	// reason as the mcp-registry routes below. The annotation has to sit in
	// the comment run IMMEDIATELY above the registration or it is ignored.
	// openapi: query limit:integer offset:integer
	r.mux.Handle("GET /api/v1/chains", authed(wsCtx(http.HandlerFunc(chainsListH.List))))

	// Harbor Master: HITL approvals inbox. Enqueue side runs inside
	// the orchestrator's gate; this handler is list + decide for humans.
	ah := NewApprovalsHandler(r.db, r.logger, r.Journal())
	// Hub is what lets an ephemeral-hire decision (issue #1209) push the
	// agent status flip to open dashboards without a poll.
	ah.SetHub(r.hub)
	// Both handlers strconv.Atoi these and reject anything that is not a
	// non-negative int, so `type: string` published a contract the server does
	// not honour — a generated client would happily offer `offset=next`. Same
	// annotation the chains route above carries, and it has to sit in the
	// comment run IMMEDIATELY above the registration or it is ignored.
	// openapi: query limit:integer offset:integer
	//
	// roleManage (#2233): these two used to be plain authed(wsCtx(...)) —
	// membership only, no role — while Decide/Cancel right below were
	// already roleManage. The payload these return is full JSON (Get's own
	// doc comment says so), so any workspace member, including tiers that
	// can never decide anything, could read every approval ever created.
	// Gated to match the mutation routes. Known consequence: the shipped
	// Inbox (hooks/use-approvals.ts, called from InboxV2 and the standalone
	// /approvals page) fetched this endpoint for every member regardless of
	// role — those two surfaces now gate the fetch on role client-side (see
	// their own comments) so a non-manage member gets an empty approvals
	// feed instead of a 403 banner, rather than being left broken.
	r.authedMut("GET", "/api/v1/approvals", roleManage, ah.List)
	r.authedMut("GET", "/api/v1/approvals/{id}", roleManage, ah.Get)
	r.authedMut("POST", "/api/v1/approvals/{id}/decide", roleManage, ah.Decide)
	r.authedMut("POST", "/api/v1/approvals/{id}/cancel", roleManage, ah.Cancel)
	r.authedMut("POST", "/api/v1/approvals/reset-auto-tuning", roleManage, ah.ResetAutoTuning)

	// Unified Inbox — the canonical "stuff that needs the human"
	// surface. Backed by inbox_items (migration v85). Source-of-
	// truth handlers (waitpoints, escalations, run failures) write
	// through to this table so the bell + /inbox page render from
	// one query instead of fanning out to four.
	ih := NewInboxHandler(r.db, r.logger, r.hub)
	ih.SetJournal(r.Journal())
	// openapi: query limit:integer offset:integer cursor:string q:string space:string unread:boolean attention:string deadline:string now:string day_end:string crew:string agent:string
	r.mux.Handle("GET /api/v1/inbox", authed(wsCtx(http.HandlerFunc(ih.List))))
	r.mux.Handle("GET /api/v1/inbox/count", authed(wsCtx(http.HandlerFunc(ih.UnreadCount))))
	// openapi: query q:string space:string unread:boolean attention:string deadline:string now:string day_end:string crew:string agent:string kind:string
	r.mux.Handle("GET /api/v1/inbox/counts", authed(wsCtx(http.HandlerFunc(ih.Counts))))
	r.mux.Handle("GET /api/v1/inbox/{id}", authed(wsCtx(http.HandlerFunc(ih.Get))))
	r.authedMut("PATCH", "/api/v1/inbox/{id}", roleSelf, ih.PatchState)
	// Acting on a run_needs_human card (B15, #2389): answer resumes the
	// run through the mention dispatcher wired below; take_over/dismiss
	// settle the session. Same visibility as PATCH.
	r.authedMut("POST", "/api/v1/inbox/{id}/act", roleSelf, ih.Act)
	// Bulk state transition — the tree-grouped UI's "resolve all under
	// this routine / crew" action. POST so the body can carry the id list.
	r.authedMut("POST", "/api/v1/inbox/bulk", roleSelf, ih.BulkPatchState)
	// Hard purge (admin-only) — teardown primitive for seed --nuke and
	// operator spam-cleanup. Optional ?kind= scopes the wipe.
	r.authedMut("DELETE", "/api/v1/inbox", roleManage, ih.Purge)

	// Memory health dashboard — 5-metric score with per-crew scope.
	// Read-only; available to every workspace member because the
	// output is aggregate counts and ratios, no raw entry content.
	mhh := NewMemoryHealthHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/memory/health", authed(wsCtx(http.HandlerFunc(mhh.Get))))

	// Agent inbox: consolidated "waiting on this agent" payload for the
	// Crews right-panel inbox view. One round-trip replaces four parallel
	// fetches (approvals + assignments + escalations + peer messages).
	aih := NewAgentInboxHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/agents/{agentId}/inbox", authed(wsCtx(http.HandlerFunc(aih.Handle))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/human-inbox", authed(wsCtx(http.HandlerFunc(r.agentHumanInbox))))

	// User preferences: generic key-value store for per-user UI settings
	// (panel sizes, density, last-opened tabs, …). Migration v58 created
	// the underlying table; values are arbitrary JSON owned by the FE per
	// key. Only the authenticated user can read/write their own row set.
	uph := NewUserPreferencesHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/me/preferences", authed(http.HandlerFunc(uph.List)))
	r.authedSelfMut("PUT", "/api/v1/me/preferences/{key}", uph.Set)
	r.authedSelfMut("DELETE", "/api/v1/me/preferences/{key}", uph.Delete)

	// Message reactions: per-(chat, message, emoji, user) emoji react with
	// idempotent INSERT OR IGNORE. Migration v57 created the underlying
	// table; endpoints are scoped via chats.workspace_id so cross-tenant
	// reads/writes return 404.
	mrh := NewMessageReactionsHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/chats/{chatId}/messages/{messageId}/reactions",
		authed(http.HandlerFunc(mrh.List)))
	r.authedSelfMut("POST", "/api/v1/chats/{chatId}/messages/{messageId}/reactions", mrh.Add)
	r.authedSelfMut("DELETE", "/api/v1/chats/{chatId}/messages/{messageId}/reactions/{emoji}", mrh.Remove)

	// Watch an agent run over plain HTTP (#1818). Streams the same session
	// channel the browser's WebSocket subscribes to, as newline-delimited
	// JSON, so an agent in a shell can follow a run with `curl -N` (or
	// `crewship chat stream`) instead of implementing a WS client and the
	// /api/v1/ws-token dance. Additive: the socket path is unchanged.
	//
	// COVERAGE — every run that carries a chat id is watchable here, not just
	// the chat-initiated ones. Session-channel frames used to be produced in
	// exactly one place (ws/client.go's send_message path), so a run started by
	// the scheduler, a webhook, a pipeline step or the IPC
	// POST /agents/{id}/start answered stream.open{active:false} then
	// no_active_run. #1823 moved the publication to the chokepoint those paths
	// share — orchestrator.RunAgent (see internal/orchestrator/session_stream.go)
	// — so a new dispatch path is watchable by construction. Still NOT watchable,
	// deliberately: a run with no chat row (no `session:` channel exists), and a
	// delegated/peer sub-agent run (its frames belong to the parent's turn).
	//
	// Registered under `authed` WITHOUT wsCtx on purpose. The handler
	// authorizes against the chat's OWN workspace via the hub's channel
	// authorizer — strictly stronger than a caller-supplied workspace header,
	// which this route never consults. Requiring the header would only add a
	// precondition an agent has to satisfy before it can watch anything.
	//
	// Registered unconditionally even when no hub is attached (a CLI-only or
	// test router): the handler answers 503 in that case, the same shape the
	// steer route uses below. Gating the registration on r.hub would make the
	// published OpenAPI surface depend on runtime wiring, which is exactly the
	// drift openapi_conformance_test.go exists to catch.
	//
	// Keep the handler in a NAMED local rather than inlining the constructor
	// into the Handle call: cmd/gen-openapi resolves a route's handler by
	// looking for a `local := NewSomethingHandler(...)` assignment beside the
	// registration. Inlined, it falls back to merging every same-named method
	// in the package and stamps the route with ~130 bogus query parameters in
	// openapi.gen.json. (Its lookup is a regex over this file, so do not write
	// that assignment shape for this local in a comment either — the first
	// textual match wins.)
	var runStreamSrc runStreamSource
	if r.hub != nil {
		runStreamSrc = r.hub
	}
	rsh := NewRunStreamHandler(runStreamSrc, r.logger)
	// The query knobs are parsed in parseRunStreamQuery, not in Stream itself,
	// so the generator's body scan cannot see them — declare them here.
	// openapi: query last_seq:integer follow:boolean idle:integer; responses 200,400,401,404,500,503
	r.mux.Handle("GET /api/v1/chats/{chatId}/stream", authed(http.HandlerFunc(rsh.Stream)))

	// Chat participants: who is in a multi-user group chat. Adding the first
	// extra participant flips chats.visibility to 'group' (agent responds only
	// on @mention). Scoped via chats.workspace_id like reactions.
	cph := NewChatParticipantsHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/chats/{chatId}/participants",
		authed(http.HandlerFunc(cph.List)))
	r.authedSelfMut("POST", "/api/v1/chats/{chatId}/participants", cph.Add)
	r.authedSelfMut("DELETE", "/api/v1/chats/{chatId}/participants/{userId}", cph.Remove)

	// Mid-turn steering: POST a steering message into a chat. The bridge
	// guards against racing a second run into a live turn — today the
	// message is QUEUED for the next turn (live injection is a deferred
	// follow-up). Scoped via chats.workspace_id like reactions, so
	// cross-tenant returns 404. The Steerer (chatbridge.Bridge) is wired
	// post-construction via SetSteerer; until then the route returns 503.
	r.steerHandler = NewSteerHandler(r.db, r.steerer, r.logger)
	r.authedSelfMut("POST", "/api/v1/chats/{chatId}/steer", r.steerHandler.Steer)

	// Typed feedback signal: thumbs / edit / regenerate bound to trace_id
	// for the ADLC phase-7 continuous-learning loop. Sits beside reactions
	// rather than replacing it — reactions are open-vocabulary social
	// signal, feedback is structured eval signal. Migration v96 owns
	// the table.
	mfh := NewMessageFeedbackHandler(r.db, r.logger)
	r.authedSelfMut("POST", "/api/v1/feedback", mfh.Create)
	r.mux.Handle("GET /api/v1/feedback", authed(http.HandlerFunc(mfh.List)))
	r.authedSelfMut("DELETE", "/api/v1/feedback", mfh.Delete)

	// Hooks registry: workspace members may read. Non-host writes and deletion
	// require workspace management authority. Host creation/edit/enable require
	// instance authority checked inside the handler; stopping host execution
	// also permits workspace management authority. Body/row-dependent gates
	// use roleInline while preserving the route's workspace token scope.
	hh := NewHooksHandler(r.db, r.logger)
	hh.SetJournal(r.Journal())
	//
	// The feature is paused (internal/hooks/paused.go): every route still
	// authenticates and authorizes as before, then answers 503 instead of
	// acting, so a client learns why rather than meeting a 404.
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/hooks", authed(wsCtx(hooksPausedGate(hh.List))))
	// openapi: responses 200,201,400,401,403,503
	r.authedMut("POST", "/api/v1/hooks", roleInline, hooksPausedGate(hh.Create))
	// openapi: responses 200,400,401,403,404,500,503
	r.authedMut("PATCH", "/api/v1/hooks/{id}", roleInline, hooksPausedGate(hh.Update))
	// openapi: responses 200,400,401,403,404,500,503
	r.authedMut("DELETE", "/api/v1/hooks/{id}", roleManage, hooksPausedGate(hh.Delete))
	// openapi: responses 200,401,403,503
	r.authedMut("POST", "/api/v1/hooks/{id}/enable", roleInline, hooksPausedGate(hh.Enable))
	// openapi: responses 200,401,403,503
	r.authedMut("POST", "/api/v1/hooks/{id}/disable", roleInline, hooksPausedGate(hh.Disable))

	// Watch Roster: per-workspace presence snapshot. Read-only — agent
	// runtime owns status, so there's no POST here.
	preH := NewPresenceHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/presence/roster", authed(wsCtx(http.HandlerFunc(preH.Roster))))

	// Consolidate: manual trigger for the memory-consolidation worker.
	// Lock is per-workspace + kept inside the handler so two workspaces
	// don't serialise through each other.
	conH := NewConsolidateHandler(r.db, r.logger)
	conH.SetJournal(r.Journal())
	conH.SetConsolidator(r.consolidator)
	conH.SetStorageBasePath(r.outputBasePath)
	r.authedMut("POST", "/api/v1/consolidate/run", roleManage, conH.Run)

	// PostRunTrigger — sleep-time consolidator hook (PRD §8.1). Built
	// only when a consolidator + storage root are wired; otherwise we
	// leave the trigger nil and InternalHandler.UpdateRun no-ops on
	// the call site. The trigger does its own per-(workspace, crew)
	// debouncing (default 30 min) so a chatty crew with many short
	// runs doesn't dogpile the LLM extractor.
	var postRunTrigger postRunTriggerHook
	if r.consolidator != nil && r.outputBasePath != "" {
		postRunTrigger = consolidate.NewPostRunTrigger(r.consolidator, consolidate.PostRunTriggerOptions{
			StorageBasePath: r.outputBasePath,
			BlobRoot:        r.memoryVersionsBlobRoot,
			Logger:          r.logger,
		})
	}

	// HITL proposal decision surface. When the consolidator runs in
	// ProposalMode (CREWSHIP_CONSOLIDATE_HITL=1), each extracted rule
	// set lands in .proposed/proposal-*.md + a memory_proposals row +
	// an inbox_items entry — these three endpoints are the human-
	// decision side of that flow. Explain is read-only (MANAGER+);
	// approve/reject are gated to OWNER/ADMIN by the handler itself.
	propH := NewProposedHandler(r.db, r.logger)
	propH.diffs = r.diffs
	propH.SetJournal(r.Journal())
	propH.SetBlobRoot(r.memoryVersionsBlobRoot)
	propH.SetStorageBasePath(r.outputBasePath)
	r.authedMut("POST", "/api/v1/consolidate/proposed/{id}/approve", roleManage, propH.Approve)
	r.authedMut("POST", "/api/v1/consolidate/proposed/{id}/reject", roleManage, propH.Reject)
	r.mux.Handle("GET /api/v1/consolidate/proposed/{id}/explain", authed(wsCtx(http.HandlerFunc(propH.Explain))))
	// Diff: preview the byte-level change an approve would land in
	// the canonical learned-*.md file. Read-only, MANAGER+ — same
	// auth surface as Explain. Pairs with the existing approve/
	// reject flow so the HITL UI can show a diff before the
	// operator commits.
	// openapi: responses 413,429
	r.mux.Handle("GET /api/v1/consolidate/proposed/{id}/diff", authed(wsCtx(http.HandlerFunc(propH.Diff))))

	// memory→Skills bridge HITL surface (PR #4 step 7). When the
	// consolidator auto-promotes a stable learned rule into
	// .proposed/skill-{slug}.md, these three endpoints let an
	// operator list, approve (import via the canonical skills
	// importer), or reject (delete) the staged SKILL.md. Handler is
	// stateless — disk is the source of truth; audit is via journal
	// entries. OWNER/ADMIN/MANAGER gating happens inside the handler
	// to match the canonical skill-import permission.
	skillPropH := NewSkillProposedHandler(r.db, r.logger)
	skillPropH.SetJournal(r.Journal())
	skillPropH.SetStorageBasePath(r.outputBasePath)
	// Rootless Podman leaves the crew memory tree to the container's
	// mapped uid, so staging, approval and rejection fall back to writing
	// from the crew container, as memory initialization does.
	if find := r.memoryContainerFinder(); find != nil {
		skillPropH.SetContainerWriter(r.backupDockerOps(r.dockerClient), find)
	}
	// Stash for registerInternalRoutes (runs after this) so the internal
	// agent-authoring route can reuse this instance (shared db/journal/root).
	r.skillPropHandler = skillPropH
	r.mux.Handle("GET /api/v1/skills/proposed", authed(wsCtx(http.HandlerFunc(skillPropH.List))))
	r.authedMut("POST", "/api/v1/skills/proposed/approve", roleManage, skillPropH.Approve)
	r.authedMut("POST", "/api/v1/skills/proposed/reject", roleManage, skillPropH.Reject)

	// Memory versions audit surface — the HTTP mirror of `crewship
	// memory log/show/restore`. List + show are MANAGER+ (read-only
	// audit visibility; a persona file is open to MEMBER+); restore is OWNER/ADMIN-gated inside the
	// handler. Workspace anchoring lives in the handler too — query
	// strings never carry workspace_id, so a cross-workspace probe
	// can't smuggle a foreign id through.
	mvH := NewMemoryVersionsHandler(r.db, r.logger)
	mvH.SetBlobRoot(r.memoryVersionsBlobRoot)
	r.mux.Handle("GET /api/v1/memory/versions", authed(wsCtx(http.HandlerFunc(mvH.List))))
	r.mux.Handle("GET /api/v1/memory/versions/{sha}", authed(wsCtx(http.HandlerFunc(mvH.Show))))
	r.authedMut("POST", "/api/v1/memory/versions/{sha}/restore", roleManage, mvH.Restore)

	// Memory portability — the HTTP half of `crewship memory
	// export|import`. Both directions are OWNER/ADMIN: export reads
	// every private note an agent holds (including peer cards naming
	// real people), import writes into the memory an agent will act
	// on. Neither is member-grade.
	mpH := NewMemoryPortabilityHandler(r.db, r.logger, r.outputBasePath)
	// An import writes into a tree owned by the CONTAINER user
	// (1001:1002, mode 2775 — see the docker provider's
	// buildChownInitCmd), so a host-side write is refused however correct
	// the bytes are (#1741). Wire the container path when Docker is
	// available; without it the handler falls back to writing as this
	// process, which is correct only where it owns the tree.
	if find := r.memoryContainerFinder(); find != nil {
		mpH.SetContainerWriter(r.backupDockerOps(r.dockerClient), find)
	}
	r.authedMut("GET", "/api/v1/memory/export", roleManage, mpH.Export)
	r.authedMut("POST", "/api/v1/memory/import", roleManage, mpH.Import)
	r.authedMut("POST", "/api/v1/memory/initialize", roleManage, mpH.Initialize)

	// Host-side hybrid search — combines workspace FTS + episodic
	// vec+BM25 via RRF (memory.HybridSearch primitive). MEMBER+ at
	// the handler level; workspace-anchored so cross-workspace
	// probes can't smuggle foreign ids.
	hsH := NewMemoryHybridSearchHandler(r.db, r.logger)
	hsH.SetEmbedder(r.hybridSearchEmbedder)
	hsH.SetWorkspaceProvider(r.hybridSearchProvider)
	hsH.SetJournal(r.Journal())
	hsH.SetQueryKeySeed(r.internalToken)
	// Stash for registerInternalRoutes (runs after this): the sidecar's
	// hybrid forward hits an internal-token route (#1348) that must share
	// this instance (same embedder/provider/journal wiring).
	r.hybridSearchHandler = hsH
	r.authedMut("POST", "/api/v1/memory/search/hybrid", roleSelf, hsH.Search)

	// Quartermaster eval: mission replay + regression + list. Both
	// mutating calls run in a goroutine and return 202 with a run_id
	// the caller can later poll for in the list endpoint.
	evH := NewEvalHandler(r.db, r.logger)
	evH.SetJournal(r.Journal())
	r.authedMut("POST", "/api/v1/eval/replay", roleManage, evH.Replay)
	r.authedMut("POST", "/api/v1/eval/regression", roleManage, evH.Regression)
	// openapi: query limit:integer
	r.mux.Handle("GET /api/v1/eval/runs", authed(wsCtx(http.HandlerFunc(evH.ListRuns))))
	r.mux.Handle("GET /api/v1/eval/runs/{id}", authed(wsCtx(http.HandlerFunc(evH.GetRun))))

	// MCP tool call audit (require workspace context)
	mcpAudit := NewMCPAuditHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/mcp-tool-calls", authed(wsCtx(http.HandlerFunc(mcpAudit.List))))

	// MCP Registry (public browsing, auth required; manual sync requires workspace member)
	mcpRegistry := NewMCPRegistryHandler(r.db, r.logger)
	// #1844. Both operations delegate their filters to parseRegistryFilters and
	// their paging to parsePagination (helpers.go), so neither ?trust_tier nor
	// ?featured reached the spec. Search additionally reads ?q inline.
	// openapi: query trust_tier:string featured:string limit:integer offset:integer
	r.mux.Handle("GET /api/v1/mcp-registry", authed(http.HandlerFunc(mcpRegistry.List)))
	// openapi: query trust_tier:string featured:string limit:integer offset:integer
	r.mux.Handle("GET /api/v1/mcp-registry/search", authed(http.HandlerFunc(mcpRegistry.Search)))
	r.authedMut("POST", "/api/v1/mcp-registry/sync", roleManage, mcpRegistry.Sync)

	// OAuth flow (auth required for initiate, callback is unauthenticated — uses state token)
	oauth := NewOAuthHandler(r.db, r.logger)
	if r.hub != nil {
		oauth.SetHub(r.hub)
	}
	r.mux.Handle("GET /api/v1/oauth/providers", authed(http.HandlerFunc(oauth.ListProviders)))
	// initiate/exchange/loopback run the layered role-OR-capability gate
	// inside the handler (#1034): MANAGER+ or credential.create, aligned
	// with POST /credentials since the flow lands the same OAUTH2 row.
	r.authedMut("POST", "/api/v1/oauth/initiate", roleInline, oauth.Initiate)
	r.mux.HandleFunc("GET /api/v1/oauth/callback", oauth.Callback) // No auth — uses state token
	r.authedMut("POST", "/api/v1/oauth/exchange", roleInline, oauth.Exchange)
	r.authedMut("POST", "/api/v1/oauth/loopback", roleInline, oauth.Loopback)
	// Discovery makes the daemon fetch URLs the caller and the remote server
	// choose, so it needs a workspace role, not just a session: MANAGER+, the
	// tier that may test and create the MCP integrations it serves.
	r.authedMut("POST", "/api/v1/oauth/discover", roleCreate, oauth.Discover)
	r.authedMut("POST", "/api/v1/oauth/auto-connect", roleManage, oauth.AutoConnect)

	// Crewshipd proxy + agent runtime routes (require IPC socket)
	socketPath := r.socketPath
	if socketPath == "" {
		socketPath = config.DefaultSocketPath()
	}
	proxy := NewProxyHandler(r.db, r.logger, socketPath)
	proxy.SetStoragePath(r.storagePath)
	proxy.restrictedRuns = &r.restrictedRuns
	proxy.chatDocumentExport = r.chatDocumentExport
	proxy.sheetFile = r.chatSheetFile
	chatShares := NewChatSharesHandler(r.db, proxy, r.logger)
	// The first send of a new agent chat: create the chat, store its files
	// and send the message as one idempotent step (chat v5, B10). The send
	// runs on the hub exactly like a socket send.
	chatStart := NewChatStartHandler(r.db, r.logger, proxy, r.hub)
	// openapi: responses 200,201,202,400,401,403,404,409,413,500,502,503
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/start", roleSelf, chatStart.Start)
	// A share bearer only reaches the read-only transcript handler. This route
	// intentionally bypasses session authentication and workspace selection;
	// its own validator binds the token to exactly one live chat.
	r.mux.HandleFunc("GET /api/v1/shared-chats/{shareId}/messages", chatShares.Messages)
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/shares", authed(wsCtx(http.HandlerFunc(chatShares.List))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/shares", roleSelf, chatShares.Create)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/chats/{chatId}/shares/{shareId}", roleSelf, chatShares.Revoke)
	// Chat v5: answer the last turn again or edit the person's last message
	// (contract: components/features/chat/v5/BACKEND-API.md). The handlers
	// apply the send-message audience themselves.
	var rerunStarter ChatRerunStarter
	if r.hub != nil {
		rerunStarter = r.hub
	}
	chatRerun := NewChatRerunHandler(r.db, rerunStarter, r.logger)
	// openapi: responses 202,400,401,403,404,409,422,503
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/answer-again", roleSelf, chatRerun.AnswerAgain)
	// openapi: responses 202,400,401,403,404,409,422,503
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/edit-last", roleSelf, chatRerun.EditLast)
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/context-summary", authed(wsCtx(http.HandlerFunc(chatRerun.ContextSummary))))
	r.mux.Handle("GET /api/v1/crewshipd", authed(wsCtx(http.HandlerFunc(proxy.CrewshipdHealth))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/debug", authed(wsCtx(http.HandlerFunc(proxy.AgentDebug))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/files", authed(wsCtx(http.HandlerFunc(proxy.AgentFiles))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/files/download", authed(wsCtx(http.HandlerFunc(proxy.AgentFileDownload))))
	r.authedMut("PUT", "/api/v1/agents/{agentId}/files/save", roleInline, proxy.AgentFileSave)
	// Multipart upload tied to a (agent, chat) pair. Stored as a blob in the
	// server's attachment store, outside every container; the agent copies it
	// into its run with `crewship agent attachment save`.
	// openapi: responses 200,201,400,401,403,404,500,502
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/attachments", roleCreate, proxy.AgentChatAttachment)
	// The other half of that lifecycle. Without these the bytes could be
	// created and never enumerated or reclaimed: chat blobs sit outside the
	// content-addressed sweep by design, so nothing else can collect them.
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/attachments", authed(wsCtx(http.HandlerFunc(proxy.ListAgentChatAttachments))))
	// Everything the agent made in the chat as one folder, its runs merged.
	// openapi: responses 200,400,401,403,404,500,502
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/files", authed(wsCtx(http.HandlerFunc(proxy.ListAgentChatFiles))))
	// Chat v5 V15: one attachment's bytes for the saved message's preview.
	// openapi: responses 200,400,401,403,404,500,502
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}", authed(wsCtx(http.HandlerFunc(proxy.DownloadAgentChatAttachment))))
	// openapi: responses 204,400,401,403,404,500,502
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}", roleCreate, proxy.DeleteAgentChatAttachment)
	// Moves the workspace's chat attachments uploaded before the blob store out
	// of the agents' output trees, copying only; dry_run defaults to true.
	// openapi: query dry_run:boolean; query limit:integer; responses 200,400,401,403,500,503
	r.authedMut("POST", "/api/v1/admin/attachments/chat-blob-migration", roleManage, proxy.MigrateChatAttachmentsToBlobs)
	r.mux.Handle("GET /api/v1/crews/{crewId}/files", authed(wsCtx(http.HandlerFunc(proxy.CrewFiles))))
	// Files from chats shared with the crew, named by attachment id only
	// (crew_shared_files.go): the chat's text and metadata stay private.
	r.mux.Handle("GET /api/v1/crews/{crewId}/shared-files", authed(wsCtx(http.HandlerFunc(proxy.ListCrewSharedFiles))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/shared-files/{attachmentId}", authed(wsCtx(http.HandlerFunc(proxy.DownloadCrewSharedFile))))
	// A failed scan is represented in the 200 body. Authentication can return 503
	// when credential state changes while the request is being checked.
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/crews/{crewId}/home-folders", authed(wsCtx(http.HandlerFunc(proxy.CrewHomeFolders))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/files/download", authed(wsCtx(http.HandlerFunc(proxy.CrewFileDownload))))
	r.authedMut("PUT", "/api/v1/crews/{crewId}/files/save", roleInline, proxy.CrewFileSave)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/files/delete", roleInline, proxy.CrewFileDelete)
	// Explicit access to one crew file or folder (internal/files/authz).
	r.mux.Handle("GET /api/v1/crews/{crewId}/files/grants", authed(wsCtx(http.HandlerFunc(proxy.CrewFileGrants))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/files/shared-with-me", authed(wsCtx(http.HandlerFunc(proxy.SharedCrewFiles))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/files/grants", roleInline, proxy.CreateCrewFileGrant)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/files/grants/{grantId}", roleInline, proxy.DeleteCrewFileGrant)
	// Folder operations, trash and activity (docs/specs/crew-files.md).
	r.authedMut("POST", "/api/v1/crews/{crewId}/files/mkdir", roleInline, proxy.CrewFileMkdir)
	r.authedMut("POST", "/api/v1/crews/{crewId}/files/move", roleInline, proxy.CrewFileMove)
	r.authedMut("POST", "/api/v1/crews/{crewId}/files/trash", roleInline, proxy.CrewFileTrash)
	r.mux.Handle("GET /api/v1/crews/{crewId}/files/trash", authed(wsCtx(http.HandlerFunc(proxy.CrewFileTrashList))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/files/trash/{trashId}/restore", roleInline, proxy.CrewFileRestore)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/files/trash/{trashId}", roleInline, proxy.CrewFilePurge)
	r.mux.Handle("GET /api/v1/crews/{crewId}/files/activity", authed(wsCtx(http.HandlerFunc(proxy.CrewFileActivity))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/container-files", authed(wsCtx(http.HandlerFunc(proxy.AgentContainerFiles))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/git-log", authed(wsCtx(http.HandlerFunc(proxy.AgentGitLog))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/git-diff", authed(wsCtx(http.HandlerFunc(proxy.CrewGitDiff))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/changes", authed(wsCtx(http.HandlerFunc(proxy.RunGitDiff))))
	// Run→files: the artefacts a run produced, inferred from the crew's
	// file mtimes within the run window (#839).
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/files", authed(wsCtx(http.HandlerFunc(proxy.RunFiles))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/logs", authed(wsCtx(http.HandlerFunc(proxy.AgentLogs))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/stop", roleCreate, proxy.AgentStop)
	// wsCtx is required because ChatMessages runs canRole(RoleFromContext)
	// for the workspace's read-tier gate (audit #495 follow-up). Without
	// wsCtx the role context value is empty, the gate fail-closes, and
	// every authenticated user — including OWNER — gets 403. Caught live
	// on 2026-05-22 audit (issue #539); sibling POST route at line 412
	// already wraps the full chain.
	r.mux.Handle("GET /api/v1/chats/{chatId}/messages", authed(wsCtx(http.HandlerFunc(proxy.ChatMessages))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/runs/{runId}/audit", authed(wsCtx(http.HandlerFunc(proxy.ChatRunAudit))))

	// Assignment routes (internal auth, called by sidecar on behalf of lead agents).
	// AssignmentHandler is constructed here so the public list endpoint
	// below shares the same instance; the internal-side POST/GET are
	// registered in router_internal.go.
	assign := NewAssignmentHandler(r.db, r.orch, r.hub, r.internalToken, r.logger)
	assign.loginRefresher = r.loginRefresher
	assign.SetJournal(r.Journal())
	// #810: route mission / sidecar-assign dispatch through the one
	// request-builder so sub-agents get the assembled prompt + MCP + skills
	// + crew-policy ApprovalMode instead of raw system_prompt_legacy. Shares
	// the same in-process internal-resolve URL the webhook path uses.
	if dispatchBaseURL := r.internalLoopbackURL; dispatchBaseURL != "" || r.internalBaseURL != "" {
		if dispatchBaseURL == "" {
			dispatchBaseURL = r.internalBaseURL
		}
		assign.SetResolver(chatbridge.NewIPCResolver(dispatchBaseURL, r.internalToken, r.logger))
	}
	// Stash on the Router so the server boot path can start the
	// stuck-QUEUED sweeper on this same instance (Assignments()).
	r.assignmentHandler = assign
	assign.attachments = attachments
	// #1768 item 3: an @mention in an issue comment wakes the mentioned agent.
	// Wired here rather than at NewIssueHandler because the dispatch has to be
	// the SAME AssignmentHandler /assign uses — that is what makes a mention
	// inherit the delegation caps rather than acquire a second, weaker set.
	issues.SetMentionDispatcher(assign)
	ih.SetMentionDispatcher(assign)
	if r.missionCallback != nil {
		assign.SetMissionCallback(r.missionCallback)
		// Wire AssignmentHandler as the TaskDispatcher so the MissionEngine
		// can dispatch tasks (including cross-crew) through the same code path.
		if me, ok := r.missionCallback.(*orchestrator.MissionEngine); ok {
			me.SetDispatcher(assign)
		}
	}
	// Crew assignments (public, authenticated)
	r.mux.Handle("GET /api/v1/crews/{crewId}/assignments", authed(wsCtx(http.HandlerFunc(assign.List))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/handed-work", authed(wsCtx(http.HandlerFunc(assign.ChatHandedWork))))
	r.authedMut("POST", "/api/v1/assignments/{assignmentId}/stop", roleCreate, assign.StopOne)

	// Query routes (peer-to-peer communication, standup summaries, escalations).
	// Public side registered here; internal-auth POST endpoints live in
	// router_internal.go using the same instance.
	queries := NewQueryHandler(r.db, r.orch, r.hub, r.internalToken, r.logger)
	queries.loginRefresher = r.loginRefresher
	queries.SetJournal(r.Journal())
	// Exposed for the boot path's escalation expiry sweeper — same instance,
	// so an expiry it writes wakes the waiters this handler registered.
	r.queryHandler = queries
	// #810: same builder routing for the peer-query path.
	if dispatchBaseURL := r.internalLoopbackURL; dispatchBaseURL != "" || r.internalBaseURL != "" {
		if dispatchBaseURL == "" {
			dispatchBaseURL = r.internalBaseURL
		}
		queries.SetResolver(chatbridge.NewIPCResolver(dispatchBaseURL, r.internalToken, r.logger))
	}
	// Provisioning gate for the peer-query path: registerCrewsRoutes (which sets
	// r.provisioning) runs before this, so a cold target crew builds its image
	// before a peer query runs instead of booting the bare base.
	if r.provisioning != nil {
		queries.SetProvisioner(r.provisioning)
	}

	// Crew peer conversations, standup, and escalations (public, authenticated)
	r.mux.Handle("GET /api/v1/crews/{crewId}/peer-conversations", authed(wsCtx(http.HandlerFunc(queries.ListPeerConversations))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/standup", authed(wsCtx(http.HandlerFunc(queries.Standup))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/escalations", authed(wsCtx(http.HandlerFunc(queries.ListEscalations))))
	r.authedMut("PATCH", "/api/v1/escalations/{escalationId}/resolve", roleCreate, queries.ResolveEscalation)
	// The value an agent asked a human for goes HERE, into the vault — never
	// through /resolve, which refuses text on a CREDENTIAL escalation (#2376).
	r.authedMut("POST", "/api/v1/escalations/{escalationId}/supply", roleCreate, queries.SupplyEscalationCredential)
	// Withdraw a question instead of deciding it. Same MANAGER+ gate as
	// resolve — closing out a blocking request is the same class of act
	// whichever way it is closed — but a distinct terminal state, because
	// "nobody needs this answered any more" is not the same message to an
	// agent as "no".
	r.authedMut("POST", "/api/v1/escalations/{escalationId}/cancel", roleCreate, queries.CancelEscalation)
	// Hard purge of a crew's escalations (admin-only) — teardown primitive for
	// seed --nuke; escalations have no workspace FK, so a crew delete orphans them.
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/escalations", roleManage, queries.PurgeEscalations)

	// Workspace-wide escalation count (public, authenticated)
	r.mux.Handle("GET /api/v1/escalations/pending-count", authed(wsCtx(http.HandlerFunc(queries.PendingEscalationCount))))
	// Expire every past-deadline question in this workspace, now. The
	// background sweeper and the read paths already do this; the endpoint
	// makes the mechanism operable and observable from the CLI instead of only
	// inferable from a ticker nobody can see. ADMIN+ — it writes terminal
	// states.
	r.authedMut("POST", "/api/v1/escalations/sweep-expired", roleManage, queries.SweepExpiredEscalations)

	// Cross-session conversation search (public, authenticated). Backed by
	// the conversation_messages FTS5 mirror (v111). The handler verifies
	// the requested agent belongs to the caller's workspace before the
	// agent-scoped BM25 query runs.
	convSearchHandler := NewConversationHandler(r.db, r.convSearcher)
	r.authedMut("POST", "/api/v1/conversations/search", roleSelf, convSearchHandler.Search)

	// Port exposures — agent-initiated reverse proxy for container ports.
	// MVP uses AllowAllPolicy; the registry + proxy route + CLI list/revoke
	// are all wired here in one place so swapping in a future ApprovalPolicy
	// only touches the policy argument below.
	r.portExposeRegistry = NewPortExposeRegistry(r.db, r.logger)
	// Rehydrate active exposures from DB so they survive crewshipd restarts,
	// then kick off the TTL purge goroutine. Errors are logged but don't
	// abort router setup — an empty registry is still functional.
	if err := r.portExposeRegistry.LoadFromDB(context.Background()); err != nil {
		r.logger.Warn("port expose registry: initial load failed", "error", err)
	}
	r.portExposeRegistry.StartPurger(30 * time.Second)
	// #1662: a live exposure is one of the four things that must keep a crew
	// container up. Wired here rather than in server.go because this is where
	// the registry is built; the orchestrator only learns of it through this
	// probe.
	if r.orch != nil {
		reg := r.portExposeRegistry
		r.orch.SetContainerBusyProbe(func(_ context.Context, _, containerID string) bool {
			return reg.HasContainer(containerID)
		})
	}

	peCfg := DefaultPortExposeConfig()
	if r.portExposePublicURL != "" {
		peCfg.PublicBaseURL = r.portExposePublicURL
	}
	if r.portExposeNetwork != "" {
		peCfg.NetworkName = r.portExposeNetwork
	}
	var peInspector DockerInspector
	if r.dockerClient != nil {
		dc := r.dockerClient
		peInspector = portExposeInspector{dc: dc}
	}
	portExposeH := NewPortExposeHandler(r.db, r.portExposeRegistry, peInspector, AllowAllPolicy{}, r.hub, peCfg, r.logger)

	// Capability URL — no auth; the token IS the auth. Patterns without a
	// method prefix match every HTTP verb (Go 1.22+ ServeMux), so one handler
	// entry covers GET/POST/PUT/DELETE/PATCH/HEAD/OPTIONS for the reverse
	// proxy. Two variants because trailing-slash and bare-token forms are
	// both legitimate ways users / curl might hit the capability.
	r.mux.HandleFunc("/exposed/{token}/", portExposeH.ServeExposed)
	r.mux.HandleFunc("/exposed/{token}", portExposeH.ServeExposed)

	// User-facing audit + lifecycle.
	r.mux.Handle("GET /api/v1/crews/{crewId}/port-expose", authed(wsCtx(http.HandlerFunc(portExposeH.List))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/port-expose/{id}/revoke", roleCreate, portExposeH.Revoke)

	// Webhooks (public, HMAC-secret protected)
	if r.orch != nil && r.keeperContainer != nil && r.logWriter != nil && r.internalToken != "" {
		// Pick the URL that's actually reachable from inside *this* process.
		// internalLoopbackURL (127.0.0.1:<port>) is the right pick when
		// the daemon is calling its own internal API: container-facing
		// internalBaseURL like host.docker.internal:<port> resolves via
		// /etc/hosts on the host and can land at the wrong machine on
		// multi-host lab nets — that's exactly how issue #535 manifested
		// on dev1 (host.docker.internal resolved to a different VM).
		// Fall back to internalBaseURL only when the loopback URL wasn't
		// plumbed in. No more silent `http://localhost:8080` fallback:
		// the magic value masked multi-instance setups for a long time
		// (#538), so we fail fast at boot instead.
		baseURL := r.internalLoopbackURL
		if baseURL == "" {
			baseURL = r.internalBaseURL
		}
		if baseURL == "" {
			r.logger.Error("cannot wire agent-webhook route: neither internalLoopbackURL nor internalBaseURL is set (#538)")
		} else {
			resolver := chatbridge.NewIPCResolver(baseURL, r.internalToken, r.logger)
			wh := NewWebhookHandler(r.db, r.logger, resolver, r.orch, r.hub, r.keeperContainer, r.logWriter)
			// Kept so the server can build the dispatcher that executes what
			// this route accepts. Acceptance and execution are deliberately
			// different objects now; this is the only thing that joins them.
			r.webhookHandler = wh
			// Every status is written in internal/webhook, which the body
			// scan does not read: 202 accepted / 200 ignored (§5 receipt),
			// 400 malformed or stale timestamp, 401 bad signature, 404
			// unknown agent, 413 body too large, 409 delivery conflict,
			// 429 ingress full and 503 acceptance unavailable (both with
			// Retry-After), 500 unclassified.
			// openapi: responses 200,202,400,401,404,409,413,429,500,503
			r.mux.Handle("POST /api/v1/webhooks/{crewId}/{agentId}/trigger", http.HandlerFunc(wh.ServeHTTP))
		}
	}

	return orchestrationHandlers{
		assign:         assign,
		queries:        queries,
		portExposeH:    portExposeH,
		postRunTrigger: postRunTrigger,
	}
}

// portExposeInspector resolves port-expose targets with the Docker client.
type portExposeInspector struct{ dc *client.Client }

// ContainerIP returns the container's address on network, or, for a crew on
// its own network (#2240), on that crew's network: the one named from the
// container's own crew label, never another crew's.
func (i portExposeInspector) ContainerIP(ctx context.Context, id, network string) (string, error) {
	inspectResult, err := i.dc.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	inspect := inspectResult.Container
	if inspect.NetworkSettings == nil {
		return "", errPortExposeNoNetwork
	}
	ns, ok := inspect.NetworkSettings.Networks[network]
	if (!ok || ns == nil) && inspect.Config != nil {
		if crew := inspect.Config.Labels["crewship.crew-id"]; crew != "" {
			ns, ok = inspect.NetworkSettings.Networks[provider.CrewNetworkName(network, crew)]
		}
	}
	if !ok || ns == nil || !ns.IPAddress.IsValid() {
		return "", errPortExposeNoNetwork
	}
	return ns.IPAddress.String(), nil
}

// ContainerCrew returns the crew the container is labelled for.
func (i portExposeInspector) ContainerCrew(ctx context.Context, id string) (string, error) {
	inspectResult, err := i.dc.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	if inspectResult.Container.Config == nil {
		return "", errPortExposeNoNetwork
	}
	return inspectResult.Container.Config.Labels["crewship.crew-id"], nil
}
