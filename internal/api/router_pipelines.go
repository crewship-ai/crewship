package api

// Public pipeline routes: CRUD, versioning, runs, schedules,
// webhooks (CRUD + public dispatch). The internal /pipelines/save
// route lives in router_internal.go because it shares the
// X-Internal-Token auth chain with the other sidecar IPC endpoints.

import (
	"net/http"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
)

// registerPipelineRoutes wires the public pipeline / schedules /
// webhooks surface. Returns the PipelineHandler so the orchestrator
// can (a) stash it on the Router for post-construction AgentRunner
// wiring and (b) hand `InternalSave` to the internal-routes registrar.
func (r *Router) registerPipelineRoutes() *PipelineHandler {
	authed := r.authMw.RequireAuth
	wsCtx := r.authMw.RequireWorkspace

	// Pipelines — declarative DSL workflows persisted per-workspace and
	// reusable across crews. Runner is wired post-construction by the
	// orchestrator boot path; an unwired runner returns 503 from /run
	// so the rest of the surface (List/Get/Delete/DryRun) stays usable
	// for read-only inspection during boot. Public test_run validates a
	// draft with a workspace-scoped save proof; the internal test_run route
	// serves agent authoring. Neither dispatches a real run; /run does.
	pipes := NewPipelineHandler(r.db, r.logger, nil, nil)
	pipes.diffs = r.diffs
	pipes.runTokenSecret = r.internalToken
	pipes.policyJournal = r.journal
	if writer, ok := r.journal.(journal.TransactionEmitter); ok {
		pipes.store.SetAuditJournal(writer)
	}
	pipes.restrictedWorkflow = func() *restrictedworkflow.Service { return r.restrictedWorkflow }
	pipes.storagePath = r.storagePath
	// The routine detail's `files` member reads the author crew's shared
	// volume over the same crewshipd socket the Files panel proxies to.
	crewSocket := r.socketPath
	if crewSocket == "" {
		crewSocket = config.DefaultSocketPath()
	}
	pipes.SetCrewFileReader(newIPCCrewFileReader(crewSocket))
	r.PipelinesHandler = pipes // expose for orchestrator wiring
	// `crewship` step dispatch — loopback HTTP to our own internal API with
	// the master token. Options are applied before route registration, so the
	// loopback URL and token are known here. A deployment without a loopback
	// URL gets nil and crewship steps fail closed with a wiring hint.
	pipes.SetCrewshipActions(newCrewshipActions(r.internalLoopbackURL, r.internalToken, r.PolicyResolver(), r.db, r.logger))
	// openapi: query author_crew_id:string include_ephemeral:string include_hidden:string limit:integer offset:integer order:string status:string tag:string; responses 200,400
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines", authed(wsCtx(http.HandlerFunc(pipes.List))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}", authed(wsCtx(http.HandlerFunc(pipes.Get))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/access/me", authed(wsCtx(http.HandlerFunc(pipes.MyRoutineAccess))))
	// roleInline: Run enforces its own layered gate (MANAGER+ role OR an
	// explicit routine.run capability), the same arrangement
	// POST /pipeline-schedules uses below. Leaving roleCreate here would
	// have 403'd a capability-granted MEMBER in the middleware, before the
	// handler that knows about the grant ever ran — the route's role and
	// the handler's rule have to be the same rule, and the handler is
	// where the capability lookup lives.
	//
	// run_batch stays roleCreate on purpose: the capability is scoped to
	// invoking A routine, and fanning one out across a 50-item batch is a
	// different amount of spend to hand a member.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routine-runs/{runId}", authed(wsCtx(http.HandlerFunc(r.restrictedWorkflowResult))))
	// openapi: responses 200,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routine-library", authed(wsCtx(http.HandlerFunc(r.restrictedRoutineLibrary))))
	// openapi: responses 200,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}", authed(wsCtx(http.HandlerFunc(r.restrictedRoutineLibrary))))
	// openapi: query limit:integer offset:integer; responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/runs", authed(wsCtx(http.HandlerFunc(r.restrictedRoutineRunHistory))))
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/runs/{runId}", authed(wsCtx(http.HandlerFunc(r.restrictedRoutineRunHistory))))
	// openapi: responses 200,401,403,404,409,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft", authed(wsCtx(http.HandlerFunc(r.restrictedRoutineDraft))))
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft", roleInline, r.restrictedRoutineDraft)
	// openapi: responses 200,400,401,403,404,409,422,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft/validate", roleInline, r.routinePublicationValidate)
	// openapi: responses 200,400,401,403,404,409,422,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft/publish", roleInline, r.routinePublicationPublish)
	// Publish holder or trusted OWNER/ADMIN; checked in the writer transaction.
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/unpublish", roleInline, r.routinePublicationUnpublish)
	// 503 carries code restricted_runtime_unavailable when no private runtime is installed (#2877).
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routines", authed(wsCtx(http.HandlerFunc(r.restrictedRoutineCatalog))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-routine-runs", authed(wsCtx(http.HandlerFunc(r.restrictedWorkflowResults))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/run", roleInline, pipes.Run)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/run_batch", roleCreate, pipes.RunBatch)
	// Per-step prompt/model override layer (v121) — tweak a step without
	// bumping the routine version.
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/tags", roleCreate, pipes.AddPipelineTags)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/tags/{tag}", roleCreate, pipes.RemovePipelineTag)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/overrides", authed(wsCtx(http.HandlerFunc(pipes.ListStepOverrides))))
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/steps/{stepId}/override", roleCreate, pipes.SetStepOverride)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/steps/{stepId}/override", roleCreate, pipes.DeleteStepOverride)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/dry_run", roleCreate, pipes.DryRun)
	// Single-step debug: execute ONE agent_run step against a fixture, no DAG,
	// no persisted run record. The "unit test for a step" (see StepRun).
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/step_run", roleCreate, pipes.StepRun)
	// Public draft-validation gate behind the UI "Test run" button: dry-run
	// validates an UNSAVED definition and mints the save_token Save verifies.
	// Distinct from /internal/pipelines/test_run (sidecar, X-Internal-Token) —
	// this one is JWT-authed so a browser/CLI can reach it. Literal "test_run"
	// beats the {slug} catch-all in net/http matching, so no ordering hazard.
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/test_run", roleCreate, pipes.TestRun)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}", roleManage, pipes.Delete)
	// Routine governance (maker-checker + admin airbag). approve/reject are
	// MANAGER+ (canRole "create"); disable/enable are OWNER/ADMIN
	// (canRole "manage"). Literal sub-segments beat the {slug} catch-all in
	// net/http's matcher, so no ordering hazard.
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/approve", roleCreate, pipes.Approve)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/reject", roleCreate, pipes.Reject)
	// Standing approval grants: a gate the operator keeps waving through
	// can be told to stop asking. MANAGER+ to grant or revoke — the same
	// bar as approving the routine itself — while the list is readable by
	// anyone who can see the routine, because "which gates are disarmed"
	// is not a secret from the people whose work flows through them.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/trust", authed(wsCtx(http.HandlerFunc(pipes.ListTrustGrants))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/trust", roleCreate, pipes.GrantTrust)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/trust/{grantId}", roleCreate, pipes.RevokeTrust)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/disable", roleManage, pipes.Disable)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/enable", roleManage, pipes.Enable)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/runs", authed(wsCtx(http.HandlerFunc(pipes.ListRuns))))
	// run-records hits the v83 pipeline_runs table directly — column-typed
	// reads beat the LIKE+json_extract scan ListRuns does over journal_entries.
	// Returns 503 when runStore is not wired so legacy clients can fall
	// back gracefully to /runs.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run-records", authed(wsCtx(http.HandlerFunc(pipes.ListRunRecords))))
	// Versioning — every save creates an immutable history row;
	// rollback flips head to a prior version (history preserved).
	// User-facing save (UI "New routine" flow). MANAGER+ role
	// required. Distinct from /internal/pipelines/save which the
	// sidecar uses with X-Internal-Token; this route uses normal
	// JWT auth and records authorship as the calling user.
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/fixture_test", roleCreate, pipes.FixtureTest)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/save", roleCreate, pipes.Save)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/drafts", authed(wsCtx(http.HandlerFunc(pipes.ListDrafts))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/draft", authed(wsCtx(http.HandlerFunc(pipes.GetDraft))))
	// Chat v5 K5: per-run cost estimate for the routine proposal card.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/cost-estimate", authed(wsCtx(http.HandlerFunc(pipes.RoutineCostEstimate))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/drafts", roleCreate, pipes.SaveDraft)
	// openapi: responses 201,400,401,403,409,422,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/publish", roleCreate, pipes.PublishDraft)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/draft", roleCreate, pipes.DeleteDraft)

	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/versions", authed(wsCtx(http.HandlerFunc(pipes.ListVersions))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/versions/{n}", authed(wsCtx(http.HandlerFunc(pipes.GetVersion))))
	// #1422 item 5: native version diff (`?from=N&to=M`) — unified diff of
	// two versions' definitions, no external round-trip needed.
	// openapi: responses 413,429
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/diff", authed(wsCtx(http.HandlerFunc(pipes.DiffVersions))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/rollback", roleManage, pipes.Rollback)
	// Marketplace prep: portable JSON bundles for cross-workspace
	// transfer. Export is read-only; import requires author_crew_id
	// in the body since bundles are deliberately
	// installation-independent.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/export", authed(wsCtx(http.HandlerFunc(pipes.ExportPipeline))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/import", roleCreate, pipes.ImportPipeline)
	// Waitpoints — StepWait approval persistence + UI inbox surface.
	// Pending waitpoints flow into the same Inbox as Keeper approvals.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/waitpoints", authed(wsCtx(http.HandlerFunc(pipes.ListPendingWaitpoints))))
	// The 403 (agent or unidentified decider, B14 #2388) and 409 (already
	// decided) are produced by replyWaitpointDecideError, outside the
	// handler body, so they are declared here.
	// openapi: responses 200,400,401,403,409,500,503
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/waitpoints/{token}/approve", roleCreate, pipes.ApproveWaitpoint)
	// Mint (or rotate) a waitpoint's public callback URL, shown once (#1910).
	// The approve route's own tier: the URL can release the gate without auth.
	// openapi: responses 201,400,401,403,404,409,422,500,503
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/waitpoints/{token}/callback-token", roleCreate, pipes.MintWaitpointCallbackToken)
	// Health table (ODCH-RT-07): last 20 outcomes, success rate and a rolling
	// window of runs and spend per routine. Its own path, not under
	// /pipelines/, so no routine slug can shadow it.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-health", authed(wsCtx(http.HandlerFunc(pipes.GetHealth))))
	// Routine templates (ODCH-RT-22). Their own path so no slug can shadow it.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-templates", authed(wsCtx(http.HandlerFunc(pipes.ListTemplates))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-templates/{id}", authed(wsCtx(http.HandlerFunc(pipes.GetTemplate))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-templates", roleCreate, pipes.CreateTemplate)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipeline-templates/{id}", roleCreate, pipes.DeleteTemplate)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-templates/{id}/use", roleCreate, pipes.UseTemplate)
	// Routine folders (ODCH-RT-01): organise the Routines panel. Literal
	// "move" under /pipeline-folders cannot collide with {id}, which only has
	// PATCH and DELETE.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-folders", authed(wsCtx(http.HandlerFunc(pipes.ListFolders))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-folders", roleCreate, pipes.CreateFolder)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-folders/move", roleCreate, pipes.MoveToFolder)
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/pipeline-folders/{id}", roleCreate, pipes.UpdateFolder)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipeline-folders/{id}", roleCreate, pipes.DeleteFolder)
	// Pipeline schedules — cron triggers for saved pipelines (the
	// Routines integration). CRUD-only; the scheduler runs in-process
	// in cmd_start and reads the table directly.
	// openapi: query limit:integer offset:integer; responses 200,400
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-schedules", authed(wsCtx(http.HandlerFunc(pipes.ListSchedules))))
	// Next-five-fire-times preview (B9, #2362, §13.2 "When"). Registered
	// before the create route reads naturally but ordering doesn't matter
	// here — "preview" can never collide with {scheduleId} because no GET
	// .../pipeline-schedules/{scheduleId} route exists to conflict with.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-schedules/preview", authed(wsCtx(http.HandlerFunc(pipes.PreviewSchedule))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-schedules", roleInline, pipes.CreateSchedule)
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}", roleManage, pipes.UpdateSchedule)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}", roleManage, pipes.DeleteSchedule)
	// Force-fire a schedule out of cycle (CLI: `routine schedules now`).
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}/run", roleCreate, pipes.RunSchedule)
	// Activate a draft trigger raised by atomic routine authoring (B8,
	// #2359): the one decision its inbox review item asks for.
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}/activate", roleCreate, pipes.ActivateSchedule)
	// Run control — cancel + active list. The cancel API is the
	// other half of concurrency control: a stuck run holds a slot
	// until either it finishes or the operator pre-empts it.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/runs/active", authed(wsCtx(http.HandlerFunc(pipes.ListActiveRuns))))
	// Per-routine monthly budget meter (#1422 item 3): GET reads
	// budget-vs-actual for one routine, PATCH sets/clears the cap
	// (manage-tier — same as pausing/disabling a routine), and the
	// workspace roll-up lists every routine with a budget set or spend
	// this month. budget-summary is a single literal segment after
	// /pipelines/ (depth 1) vs {slug}/budget's depth 2, so it can't
	// collide with the per-slug route the way /pipelines/runs/... would
	// (see the comment below on /pipeline-runs/).
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/budget-summary", authed(wsCtx(http.HandlerFunc(pipes.GetBudgetSummary))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/checkup", authed(wsCtx(http.HandlerFunc(pipes.GetCheckup))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/budget", authed(wsCtx(http.HandlerFunc(pipes.GetBudget))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/origin-binding", authed(wsCtx(http.HandlerFunc(pipes.GetOriginBinding))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/origin-binding", roleManage, pipes.ClearOriginBinding)
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/budget", roleManage, pipes.SetBudget)
	// Appearance is presentation, so it sits at the create tier rather
	// than manage: picking an icon is not an operational act, and a
	// MEMBER who can author a routine can reasonably label it.
	// openapi: responses 200,400,401,403,404,500
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/appearance", roleCreate, pipes.SetAppearance)
	// Cross-run routine state (#1420). The DSL can only WRITE a watermark
	// ({{ routine.state.* }} + state_write), so a bad cursor silently made every
	// later run a no-op with no way to inspect or correct it short of a DB
	// shell. Read is member-tier (diagnosis); every mutation is manage-tier
	// because a watermark governs what UNATTENDED runs do — same blast radius
	// as disabling the routine, hence the same tier as /budget's PATCH.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/state", authed(wsCtx(http.HandlerFunc(pipes.GetState))))
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/state/{key}", roleManage, pipes.SetState)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/state/{key}", roleManage, pipes.DeleteStateKey)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/state", roleManage, pipes.ClearState)
	// Single-run + workspace-list lookups under /pipeline-runs/ (top-
	// level resource) instead of /pipelines/runs/ because the latter
	// collides with /pipelines/{slug}/runs in net/http's pattern-
	// matcher: both resolve "/pipelines/runs/runs" without a tie-
	// breaker. Workspace list also stays out of /pipelines/{slug}/
	// because it spans every pipeline.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs", authed(wsCtx(http.HandlerFunc(pipes.ListWorkspaceRuns))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/calendar", authed(wsCtx(http.HandlerFunc(pipes.RoutineCalendar))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/calendar.ics", authed(wsCtx(http.HandlerFunc(pipes.RoutineCalendarICS))))
	// #1844. The #863 sub-span I/O gate is read in resolveIOStep
	// (pipeline_runs.go), not in GetRun's body, so neither name reached the
	// spec. ?include_io=1 inlines every span's input/output, ?io_step=<stepId>
	// only that step's.
	// openapi: query include_io:string io_step:string
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}", authed(wsCtx(http.HandlerFunc(pipes.GetRun))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/executions", authed(wsCtx(http.HandlerFunc(pipes.RunExecutions))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/artifacts", authed(wsCtx(http.HandlerFunc(pipes.RunArtifacts))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/tree", authed(wsCtx(http.HandlerFunc(pipes.GetRunTree))))
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/metadata", roleCreate, pipes.UpdateRunMetadata)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/signal", roleCreate, pipes.SignalRun)
	// Topic-scoped delivery: same act as the per-run signal above, addressed
	// by (workspace, event_type) instead of by run id, so an event source
	// that does not know which runs are parked can still wake them. Same
	// role tier for the same reason — it resumes someone's parked run.
	// Workspace-level (not under /pipeline-runs/) because the whole point is
	// that there is no run id: the topic, not a run, is the resource.
	// (No `// openapi:` annotation here: gen-openapi attaches the last
	// annotation within 400 chars to EVERY route that follows it, so one
	// here silently rewrites the /logs route below as well.)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/signals", roleCreate, pipes.SignalWorkspace)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/logs", authed(wsCtx(http.HandlerFunc(pipes.RunLogs))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/runs/{runId}/cancel", roleManage, pipes.CancelRun)
	// Observability (replay-with-original-inputs pattern): replay a failed run
	// with its original inputs, bulk-replay a fingerprint group, and list
	// failures bucketed by fingerprint. errors/bulk_replay are registered before
	// the {runId} replay so the literal segments win net/http matching.
	// Deferred dispatch (delay/ttl/debounce/priority) — list + cancel
	// parked triggers. Registered before {slug} routes so the literal
	// "pending" segment wins net/http matching.
	// openapi: query status:string; responses 200,400,500,503
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/pending", authed(wsCtx(http.HandlerFunc(pipes.ListPendingRuns))))
	// openapi: responses 200,404,500,503
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-pending/{pendingId}", authed(wsCtx(http.HandlerFunc(pipes.GetPendingRun))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/pending/{pendingId}/cancel", roleCreate, pipes.CancelPendingRun)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipelines/runs/errors", authed(wsCtx(http.HandlerFunc(pipes.ListErrorGroups))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/runs/bulk_replay", roleCreate, pipes.BulkReplayRuns)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipelines/runs/{runId}/replay", roleCreate, pipes.ReplayRun)
	// Pipeline webhooks — event-driven trigger surface alongside
	// cron schedules. CRUD requires auth; the public dispatch
	// endpoint authenticates via the token + optional HMAC instead.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/pipeline-webhooks", authed(wsCtx(http.HandlerFunc(pipes.ListWebhooks))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-webhooks", roleCreate, pipes.CreateWebhook)
	// Edit in place (F21, B9 #2362): name / target / inputs_template /
	// enabled / rate limit, with the token never rotating and the signing
	// secret rotating only when the caller explicitly opts in.
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/pipeline-webhooks/{webhookId}", roleManage, pipes.UpdateWebhook)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/pipeline-webhooks/{webhookId}/test", roleCreate, pipes.DryRunWebhook)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/pipeline-webhooks/{webhookId}", roleManage, pipes.DeleteWebhook)
	// Routine webhook receipts — what a routine delivery leaves behind:
	// its identity, the body's fingerprint and the run it produced. Read
	// only; the raw payload is never returned.
	receipts := NewRoutineReceiptsHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/routine-webhook-receipts", authed(wsCtx(http.HandlerFunc(receipts.List))))
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/routine-webhook-receipts/{receiptId}", authed(wsCtx(http.HandlerFunc(receipts.Get))))
	// Public dispatch — no `authed` wrapper. The token in the path
	// is the auth surface; signing_secret + HMAC layered on top.
	r.mux.HandleFunc("POST /api/v1/webhooks/{token}", pipes.FireWebhook)
	r.mux.HandleFunc("POST /api/v1/webhooks/{token}/github-pull-request", pipes.FireGitHubPullRequest)
	// Public waitpoint completion — an external system completes a wait
	// via callback URL with no workspace JWT (the high-entropy secret is
	// the auth, same model as webhook dispatch). The secret is minted by
	// …/waitpoints/{token}/callback-token and stored only as a digest (#1910).
	// openapi: responses 200,400,409,500,503
	r.mux.HandleFunc("POST /api/v1/waitpoint-tokens/{token}", pipes.CompleteWaitpointToken)
	// Internal /api/v1/internal/pipelines/save route is registered
	// alongside the other /internal endpoints in router_internal.go.

	return pipes
}
