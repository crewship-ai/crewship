package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
	"github.com/crewship-ai/crewship/internal/runverdict"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// PipelineHandler exposes the workspace-scoped HTTP surface for
// pipelines. It owns the Store + Executor; the AgentRunner is
// injected from the outside (orchestrator adapter in production,
// stub in tests) so the handler can be wired and tested before the
// real orchestrator integration lands.
type PipelineHandler struct {
	// syncRunHooks are test seams of runSynchronously; zero in production.
	syncRunHooks syncRunHooks
	// Shorter times for tests of agent runs; zero in production.
	agentAnswerWithin, agentStopEvery time.Duration
	// agentStopRequested: see SetAgentStopSignal.
	agentStopRequested func(runID string) <-chan struct{}
	// followAgentStop: see SetAgentStopFollower.
	followAgentStop func(runID string) (ended func(mayFinish bool))
	// beforeAgentRun is a test seam ahead of an agent's run; nil in production.
	beforeAgentRun func(context.Context)
	diffs          *diffComputeBudget
	// runTokenSecret authenticates optional fresh invocation provenance.
	runTokenSecret string
	// queuedKeys serialises same-key manual starts around capacity queuing.
	queuedKeys         queuedKeyLocks
	restrictedWorkflow func() *restrictedworkflow.Service
	storagePath        string
	db                 *sql.DB
	logger             *slog.Logger
	store              *pipeline.Store
	resolver           *pipeline.Resolver
	runner             pipeline.AgentRunner
	emitter            pipeline.Emitter
	policyJournal      journal.Emitter          // router journal; origin-binding clears append their chained audit on the writer tx
	waitpoints         pipeline.WaitpointStore  // optional; nil → wait approval steps fall back to in-memory timeout
	ws                 pipeline.WSBroadcaster   // optional; nil → no live pipeline event push to frontend
	schedules          *pipeline.ScheduleStore  // optional; nil → schedule endpoints return 503
	runs               *pipeline.RunRegistry    // optional; nil → cancel endpoint returns 503
	webhooks           *pipeline.WebhookStore   // optional; nil → webhook endpoints return 503
	runStore           *pipeline.RunStore       // optional; nil → list-runs falls back to journal LIKE scan, no persistence
	codeRunner         pipeline.CodeRunner      // optional; nil → type:code steps fail closed with a wiring hint
	scriptRunner       pipeline.ScriptRunner    // optional; nil → type:script steps fail closed with a wiring hint
	signals            *pipeline.SignalRegistry // optional; shared registry for wait:event signal delivery (Wave 4.3)
	// crewshipActions dispatches `crewship` steps over loopback HTTP to the
	// daemon's own internal API. Set by the router once the loopback URL and
	// internal token are known; nil → crewship steps fail closed with a
	// wiring hint (they are pure side effect — silence would be worse).
	crewshipActions pipeline.CrewshipActions
	// crewFiles reads the author crew's shared volume for the routine
	// detail's `files` member (pipeline_files.go). nil → every declared
	// file is reported present:false; the detail never fails on it.
	crewFiles crewFileReader
	// trustGrantStore backs the standing-approval endpoints. Assigned by
	// NewPipelineHandler before the handler serves anything; nil only in
	// tests that build this struct as a literal, where trustGrants()
	// falls back without writing (see pipeline_trust.go).
	trustGrantStore *pipeline.TrustGrantStore
	// runVerdict resolves the post-run outcome verdict's provider+model
	// (#1403) for routine runs, at the moment a run terminates — same
	// wiring as internal.InternalHandler's for ad-hoc agent runs, and
	// same reason it is a resolver rather than a value (#1556). nil → no
	// verdict hook installed (NewWiredExecutor's degraded-mode contract).
	runVerdict runverdict.Resolver
	// saveTokenSecret signs the optional save_token returned by
	// /test_run and verified by /save. Lets save flows skip the body-
	// trust on last_test_run_at (callers can otherwise mint timestamps;
	// see PIPELINES.md §17 threat model). When unset, save falls back
	// to the timestamp-based gate. Production wiring sets this to the
	// process internal token at boot.
	saveTokenSecret []byte

	// lifecycleCtx is the context background webhook-dispatched runs
	// derive from — the server's run context in production (cancelled
	// at shutdown), context.Background() when unset. Deliberately NOT
	// the HTTP request context: a webhook sender closing its connection
	// must not cancel an in-flight run server-side.
	lifecycleCtx context.Context

	// webhookDispatchWG tracks async webhook and signal-resume goroutines,
	// mirroring AssignmentHandler.dispatchWG — graceful shutdown (and
	// tests) drain in-flight dispatches via WaitWebhookDispatches
	// instead of orphaning them mid-write.
	webhookDispatchWG sync.WaitGroup
	// webhookDispatchBarrier, when non-nil, holds every async webhook run
	// before the executor is entered — before any run record exists. Tests
	// use it to observe the window between the 202 and the run record;
	// production leaves it nil.
	webhookDispatchBarrier <-chan struct{}

	// verdictWG is the shared group every executor this handler builds
	// (newExecutor) — plus the boot-time executors that opt in via
	// VerdictWaitGroup() — registers its async post-run verdict goroutine
	// on, so shutdown can drain in-flight verdicts (DrainVerdicts) before
	// the journal writer closes (#1403).
	verdictWG sync.WaitGroup

	// parkedCancelStage fires in CancelRun's parked-run path at "before-fence"
	// (the row read WAITING, the run's registry entry not yet taken) and at
	// "fenced" (entry held, row not yet re-read or committed). Test
	// rendezvous for the cancel/resume race (#2910); nil in production.
	parkedCancelStage func(stage, runID string)
}

// NewPipelineHandler wires the pipeline subsystem against an
// existing DB handle. AgentRunner and Emitter are accepted as
// dependencies so the call site (router setup) can pass either the
// real orchestrator adapter + journal.Writer, or stubs for tests.
//
// Both runner and emitter may be nil at construction time; the
// handler bails with a 503 from any endpoint that needs the runner
// when it is not wired, and silently no-ops the journal when the
// emitter is missing.
func NewPipelineHandler(db *sql.DB, logger *slog.Logger, runner pipeline.AgentRunner, emitter pipeline.Emitter) *PipelineHandler {
	store := pipeline.NewStore(db)
	resolver := pipeline.NewResolver(db)
	return &PipelineHandler{
		db:              db,
		logger:          logger,
		store:           store,
		diffs:           defaultDiffComputeBudget(),
		resolver:        resolver,
		runner:          runner,
		emitter:         emitter,
		trustGrantStore: pipeline.NewTrustGrantStore(db),
	}
}

// SetRunner lets the orchestrator wire its AgentRunner adapter into
// an already-constructed handler. The router builds handlers before
// the orchestrator boots, so we accept post-construction injection.
func (h *PipelineHandler) SetRunner(r pipeline.AgentRunner) {
	h.runner = r
}

// SetCodeRunner wires execution of type:code steps. Without it, code steps
// fail closed with a wiring hint. Production wires the deterministic,
// token-zero pipeline.ExprCodeRunner at boot (cmd_start.go).
func (h *PipelineHandler) SetCodeRunner(r pipeline.CodeRunner) {
	h.codeRunner = r
}

// SetScriptRunner wires execution of type:script steps (bundled scripts exec'd
// in the crew container). Without it, script steps fail closed with a wiring
// hint. Production wires the OrchestratorRunner at boot (cmd_start.go) — the
// same object as the AgentRunner, which implements both interfaces.
func (h *PipelineHandler) SetScriptRunner(r pipeline.ScriptRunner) {
	h.scriptRunner = r
}

// ScriptRunner returns the wired script-step runner (may be nil) so the
// unattended executor construction paths (boot resume, cron scheduler in
// cmd_start.go) reuse the same runner as the HTTP path.
func (h *PipelineHandler) ScriptRunner() pipeline.ScriptRunner {
	return h.scriptRunner
}

// SetSaveTokenSecret enables the HMAC-signed save_token flow so save
// callers don't have to body-trust last_test_run_at. Pass any
// process-stable secret (server.go uses the existing internal token).
// Without it, the timestamp-trust path remains the only gate-pass.
func (h *PipelineHandler) SetSaveTokenSecret(secret []byte) {
	h.saveTokenSecret = secret
}

// SetRunStore wires the pipeline_runs persistence layer (migration
// v83). The executor created via newExecutor in this handler picks
// up the store via WithRunStore, and the ListRuns API hits this
// store directly when present (column-typed reads beat LIKE-scanning
// journal_entries). Without it, runs persist only in journal_entries
// and list-runs falls back to the legacy scan path.
func (h *PipelineHandler) SetRunStore(s *pipeline.RunStore) {
	h.runStore = s
}

// SetCrewshipActions wires the `crewship` step kind's dispatcher. Called by
// the router after options are applied, since the loopback URL and internal
// token arrive that way.
func (h *PipelineHandler) SetCrewshipActions(a pipeline.CrewshipActions) {
	h.crewshipActions = a
}

// CrewshipActions exposes the wired dispatcher (nil until set) so the
// boot-time executors in cmd/crewship/cmd_start.go share it with the HTTP
// path — a step kind that works when you click Run and fails at 03:00 is the
// exact drift NewWiredExecutor exists to prevent.
func (h *PipelineHandler) CrewshipActions() pipeline.CrewshipActions {
	if h == nil {
		return nil
	}
	return h.crewshipActions
}

// SetSignalRegistry wires the shared in-process run-signal registry so
// wait:event steps and the signal endpoint share delivery channels.
func (h *PipelineHandler) SetSignalRegistry(s *pipeline.SignalRegistry) {
	h.signals = s
}

// SetRunVerdict wires the resolver the executors this handler builds ask
// for the LLM provider + model to generate a post-run outcome verdict
// (#1403) for routine runs. Called per terminating run, so a change to
// the run_summary aux slot reaches executors that are already running
// (#1556). A nil resolver disables verdict generation entirely.
func (h *PipelineHandler) SetRunVerdict(resolve runverdict.Resolver) {
	h.runVerdict = resolve
}

// SignalRegistry exposes the wired registry (nil until set) so the
// scheduler/dispatcher executor can share it.
func (h *PipelineHandler) SignalRegistry() *pipeline.SignalRegistry {
	return h.signals
}

// SetJournal wires a journal Emitter post-construction so journal
// emission lands in production but stays no-op in tests.
func (h *PipelineHandler) SetJournal(e pipeline.Emitter) {
	h.emitter = e
}

// SetWaitpointStore wires the production WaitpointStore so StepWait
// approval steps persist their token state across process restarts.
// Without it, approval steps fall back to in-memory + 60s timeout
// (useful for dev, broken for any real approval workflow).
func (h *PipelineHandler) SetWaitpointStore(w pipeline.WaitpointStore) {
	h.waitpoints = w
	// Refused decisions append the workspace chain with the router's key.
	if store, ok := w.(*pipeline.SQLWaitpointStore); ok {
		if writer, ok := h.policyJournal.(journal.TransactionEmitter); ok {
			store.SetAuditJournal(writer)
		}
	}
}

// SetWSBroadcaster wires the WebSocket hub so pipeline run + step
// events stream live to subscribed clients (PipelineRunNode in the
// graph updates without polling). Without it, the frontend catches
// up via journal polling only.
func (h *PipelineHandler) SetWSBroadcaster(b pipeline.WSBroadcaster) {
	h.ws = b
}

// SetScheduleStore wires the pipeline_schedules persistence layer
// so the schedule CRUD endpoints have something to talk to.
// Without it, those endpoints reply 503 (the rest of the pipeline
// surface keeps working).
func (h *PipelineHandler) SetScheduleStore(s *pipeline.ScheduleStore) {
	h.schedules = s
}

// Runner exposes the wired AgentRunner so the in-process scheduler
// can build its own Executor with the same runner the HTTP path uses.
// Returns nil if SetRunner hasn't been called yet.
func (h *PipelineHandler) Runner() pipeline.AgentRunner {
	return h.runner
}

// Emitter exposes the journal Emitter so the scheduler can wire
// pipeline.run.* events into the journal stream the same way HTTP
// runs do. Returns nil if SetJournal hasn't been called.
func (h *PipelineHandler) Emitter() pipeline.Emitter {
	return h.emitter
}

// SetAgentStopSignal wires the notice that a person asked to stop an agent run.
// The channel for a run is closed as soon as they do. Without it a routine
// learns about the stop from the journal, once the agent's process has ended.
func (h *PipelineHandler) SetAgentStopSignal(requested func(runID string) <-chan struct{}) {
	h.agentStopRequested = requested
}

// SetAgentStopFollower lets a stopped agent run wait for the routines it had
// started, and say when a script of theirs could not be ended.
func (h *PipelineHandler) SetAgentStopFollower(follow func(runID string) (ended func(mayFinish bool))) {
	h.followAgentStop = follow
}

// SetRunRegistry wires the in-memory cancel + concurrency tracker.
// Without it, /runs/{runId}/cancel returns 503 and the run-level
// concurrency_key gate is silently skipped.
func (h *PipelineHandler) SetRunRegistry(r *pipeline.RunRegistry) {
	h.runs = r
}

// RunRegistry exposes the wired registry so the scheduler-side
// executor can reuse it (the scheduler runs need to compete for the
// same concurrency slots as HTTP runs).
func (h *PipelineHandler) RunRegistry() *pipeline.RunRegistry {
	return h.runs
}

// SetWebhookStore wires pipeline_webhooks persistence + dispatch.
// Without it, the webhook CRUD endpoints + the public dispatch
// endpoint return 503.
func (h *PipelineHandler) SetWebhookStore(s *pipeline.WebhookStore) {
	h.webhooks = s
}

// SetLifecycleContext wires the context async webhook dispatches
// derive their run context from. Production passes the server's run
// context (cancelled at shutdown) so background runs stop with the
// process instead of racing the DB teardown. Unset → background runs
// use context.Background().
func (h *PipelineHandler) SetLifecycleContext(ctx context.Context) {
	h.lifecycleCtx = ctx
}

// webhookDispatchContext resolves the base context for a background
// webhook run.
func (h *PipelineHandler) webhookDispatchContext() context.Context {
	if h.lifecycleCtx != nil {
		return h.lifecycleCtx
	}
	return context.Background()
}

// WaitWebhookDispatches blocks until every async webhook/signal run goroutine
// spawned so far has finished. Called during graceful shutdown after
// the listener stops (and before the journal writer closes, so
// terminal run entries still land); tests use it to drain
// deterministically. Mirrors AssignmentHandler.WaitDispatches.
func (h *PipelineHandler) WaitWebhookDispatches() {
	h.webhookDispatchWG.Wait()
}

// newExecutor centralises Executor construction so every handler
// path picks up runner/emitter/waitpoints/ws wiring identically.
// Delegates to pipeline.NewWiredExecutor — the ONE production
// construction path shared with the boot-resume scan, the cron
// scheduler, and the pending-run dispatcher (cmd/crewship) — so a
// future capability (cost cap, PII gate) wired into the factory lands
// on every path at once instead of drifting per call site.
func (h *PipelineHandler) newExecutor() *pipeline.Executor {
	return pipeline.NewWiredExecutor(pipeline.ExecutorDeps{
		Store:    h.store,
		Resolver: h.resolver,
		Runner:   h.runner,
		Emitter:  h.emitter,
		// DB derives the idempotency + step-override stores inside the
		// factory — thin, goroutine-free DB wrappers, cheap to
		// reconstruct per-run, impossible to forget at a call site.
		DB:           h.db,
		Waitpoints:   h.waitpoints,
		WS:           h.ws,
		Runs:         h.runs,
		RunStore:     h.runStore,
		CodeRunner:   h.codeRunner,
		ScriptRunner: h.scriptRunner,
		Signals:      h.signals,
		RunVerdict:   h.runVerdict,
		// Dispatch gates on the in-process call_pipeline path, so a nested
		// run faces the same integration/resource/credential preconditions
		// InternalRun applies to the agent-facing one.
		Preflight: h.RunPreflight(),
		Crewship:  h.crewshipActions,
		// Shared verdict WaitGroup: every ephemeral executor this handler
		// builds registers its async verdict goroutine here so shutdown can
		// drain them all (DrainVerdicts) before the journal writer closes.
		VerdictWG: &h.verdictWG,
		Lifetime:  h.webhookDispatchContext(),
	})
}

// VerdictWaitGroup exposes the handler's shared verdict WaitGroup so
// boot-time executors built outside the handler (resume scan, cron
// scheduler, pending dispatcher in cmd_start) can register their async
// verdicts on the SAME group and be drained together at shutdown.
func (h *PipelineHandler) VerdictWaitGroup() *sync.WaitGroup {
	return &h.verdictWG
}

// DrainVerdicts blocks until every in-flight post-run verdict goroutine
// (routine runs) has finished, or timeout elapses. Called during graceful
// shutdown after the listener stops but BEFORE the journal writer closes,
// so a verdict that was mid-generation still lands its journal entry
// instead of being silently dropped. Bounded so a wedged LLM call can't
// hang shutdown.
func (h *PipelineHandler) DrainVerdicts(timeout time.Duration) bool {
	return pipeline.WaitTimeout(&h.verdictWG, timeout)
}

// pipelineResponse is the wire shape returned by GET endpoints. We
// flatten + camelCase the persistent struct here so the on-disk
// schema can evolve without breaking the API.
type pipelineResponse struct {
	// FolderID is the routine folder it is filed in (ODCH-RT-01); list only.
	FolderID             string  `json:"folder_id,omitempty"`
	StepCount            *int    `json:"step_count,omitempty"`
	HeadVersion          *int    `json:"head_version,omitempty"`
	LastRecordedRunID    string  `json:"last_recorded_run_id,omitempty"`
	LastRunOutcome       string  `json:"last_run_outcome,omitempty"`
	ID                   string  `json:"id"`
	Slug                 string  `json:"slug"`
	Name                 string  `json:"name"`
	Description          string  `json:"description,omitempty"`
	DSLVersion           string  `json:"dsl_version"`
	DefinitionHash       string  `json:"definition_hash"`
	Ephemeral            bool    `json:"ephemeral"`
	WorkspaceVisible     bool    `json:"workspace_visible"`
	InvocationCount      int     `json:"invocation_count"`
	LastInvokedAt        *string `json:"last_invoked_at,omitempty"`
	LastInvocationStatus string  `json:"last_invocation_status,omitempty"`
	AuthorCrewID         string  `json:"author_crew_id,omitempty"`
	AuthorAgentID        string  `json:"author_agent_id,omitempty"`
	// AuthorAgentName denormalizes the author agent's display name so
	// the routines list can render "Authored by Eva" without a second
	// fetch + client-side join. Populated by the List handler via a
	// batch lookup; empty when AuthorAgentID is empty or the agent
	// was deleted.
	AuthorAgentName string `json:"author_agent_name,omitempty"`
	AuthorUserID    string `json:"author_user_id,omitempty"`
	AuthoredVia     string `json:"authored_via"`
	// Status is the governance lifecycle state: active | proposed | disabled.
	// Risky agent/user-authored routines land 'proposed' and need MANAGER+
	// approval; an OWNER/ADMIN can 'disabled' a live routine (airbag).
	Status string `json:"status"`

	// Icon and Color are presentation — a crew-icon name and a
	// gradient-palette id. Omitted when unset so the client can tell
	// "not chosen" from "chosen as empty" and fall back to deriving one
	// from the slug.
	Icon  string `json:"icon,omitempty"`
	Color string `json:"color,omitempty"`

	// RiskReasons explains WHY a routine is `proposed`. Populated only
	// on the single-routine detail response, and only while a proposal
	// is open — a reviewer needs to know what they are judging, and a
	// banner that says "awaiting approval" and nothing else asks someone
	// to approve something they cannot see.
	RiskReasons []string `json:"risk_reasons,omitempty"`
	// CredentialDestinations is every http credential step with where it
	// sends which credential; detail only, OWNER/ADMIN only (approve and
	// enable send the ids back as expected_credential_ids).
	CredentialDestinations []routineCredentialDestination `json:"credential_destinations,omitempty"`

	// InboxItemID deep-links the routine's "awaiting approval" banner
	// straight at the review row instead of the inbox root. Empty once
	// the review is resolved.
	InboxItemID string `json:"inbox_item_id,omitempty"`

	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	// LinkedIssueCount is the number of issues bound to this routine
	// via missions.routine_id. LinkedIssues holds up to the first 3
	// issue identifiers so the UI can render a "ENG-5, ENG-9 +1"
	// chip without paginating. Both populated by the List handler
	// from a single GROUP BY query.
	LinkedIssueCount int      `json:"linked_issue_count"`
	LinkedIssues     []string `json:"linked_issues,omitempty"`
	// IntegrationsRequired is the routine's declared third-party
	// integrations (Composio connector slugs). Surfaced on both list and
	// detail (it's a small array) so a UI can render a "needs Slack" chip
	// and offer a Connect action. Parsed from the stored definition —
	// there's no dedicated column. Enforced at run time (the run gate
	// blocks a run whose author crew lacks one of these).
	IntegrationsRequired []string `json:"integrations_required,omitempty"`
	// Manifest is the routine's derived capability "blast radius" — the
	// union of declared resources (datastores, tools) and what's derivable
	// from the step graph (agents, called routines, egress, integrations,
	// credentials, http/code flags). Included on the detail endpoint only
	// (it parses the definition); list responses omit it. Best-effort: a
	// malformed definition leaves it nil.
	Manifest *pipeline.Manifest `json:"manifest,omitempty"`
	Behavior *pipeline.Behavior `json:"behavior,omitempty"`
	// Draft is the unpublished revision held in pipeline_drafts for this
	// slug (#2560). Present on list and detail only while a draft row
	// exists, so the UI can say "Published v3 · Draft r2" and tell an
	// operator that Run will not use the draft. UpdatedBy is the stored
	// value — the client renders "you" when it matches the viewer.
	Draft *pipelineDraftRef `json:"draft,omitempty"`
	// Files lists what the routine runs — every script path plus file
	// paths under /crew/shared in script args/env — with presence, size,
	// timestamp and header comment read from the author crew's share when
	// reachable (pipeline_files.go). Detail only; `[]` when nothing is
	// declared. A pointer so the list can omit it while the detail always
	// carries an array, never null.
	Files *[]pipeline.FileRef `json:"files,omitempty"`
	// Definition is included on the detail endpoint only — list
	// responses omit it to keep payloads small.
	Definition json.RawMessage `json:"definition,omitempty"`
}

// pipelineDraftRef is the `draft` member of a routine response — the
// identity of the pending draft, not its document.
type pipelineDraftRef struct {
	ID        string `json:"id"`
	Revision  int    `json:"revision"`
	UpdatedAt string `json:"updated_at"`
	UpdatedBy string `json:"updated_by"`
	// TestResult is the latest Test run of exactly the definition the draft
	// holds (ODCH-RT-13); absent when it was not tested.
	TestResult *pipeline.TestResult `json:"test_result,omitempty"`
}

// enrichPipelineDrafts attaches the pending draft (if any) to each row from
// one pipeline_drafts query for the workspace — narrowed to the slug when
// there is a single row, as on the detail path. Best-effort: a query error
// logs and leaves every row without a draft.
func enrichPipelineDrafts(ctx context.Context, db *sql.DB, logger *slog.Logger, workspaceID string, rows []pipelineResponse) {
	if len(rows) == 0 || db == nil {
		return
	}
	q := `SELECT slug, id, revision, updated_at, updated_by, document_json FROM pipeline_drafts WHERE workspace_id = ?`
	args := []any{workspaceID}
	if len(rows) == 1 {
		q += ` AND slug = ?`
		args = append(args, rows[0].Slug)
	}
	res, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		logger.Warn("pipeline drafts lookup", "error", err)
		return
	}
	defer res.Close()
	bySlug := map[string]pipelineDraftRef{}
	hashOf := map[string]string{}
	for res.Next() {
		var slug, document string
		var d pipelineDraftRef
		if err := res.Scan(&slug, &d.ID, &d.Revision, &d.UpdatedAt, &d.UpdatedBy, &document); err != nil {
			logger.Warn("pipeline drafts lookup: scan", "error", err)
			continue
		}
		bySlug[slug] = d
		var doc struct {
			Definition json.RawMessage `json:"definition"`
		}
		if json.Unmarshal([]byte(document), &doc) == nil && len(doc.Definition) > 0 {
			hashOf[slug] = definitionHashHex(doc.Definition)
		}
	}
	if err := res.Err(); err != nil {
		logger.Warn("pipeline drafts lookup: rows", "error", err)
	}
	hashes := make([]string, 0, len(hashOf))
	for _, h := range hashOf {
		hashes = append(hashes, h)
	}
	tested, terr := pipeline.NewStore(db).TestResults(ctx, workspaceID, hashes)
	if terr != nil {
		logger.Warn("pipeline drafts lookup: test results", "error", terr)
	}
	for i := range rows {
		if d, ok := bySlug[rows[i].Slug]; ok {
			ref := d
			ref.TestResult = tested[hashOf[rows[i].Slug]]
			rows[i].Draft = &ref
		}
	}
}

func toPipelineResponse(p *pipeline.Pipeline, includeDefinition bool) pipelineResponse {
	out := pipelineResponse{
		ID:                   p.ID,
		Slug:                 p.Slug,
		Name:                 p.Name,
		Description:          p.Description,
		DSLVersion:           p.DSLVersion,
		DefinitionHash:       p.DefinitionHash,
		Ephemeral:            p.Ephemeral,
		WorkspaceVisible:     p.WorkspaceVisible,
		InvocationCount:      p.InvocationCount,
		LastInvocationStatus: p.LastInvocationStatus,
		Icon:                 p.Icon,
		Color:                p.Color,
		AuthorCrewID:         p.AuthorCrewID,
		AuthorAgentID:        p.AuthorAgentID,
		AuthorUserID:         p.AuthorUserID,
		AuthoredVia:          string(p.AuthoredVia),
		Status:               p.Status,
		CreatedAt:            p.CreatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
		UpdatedAt:            p.UpdatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
	}
	if p.LastInvokedAt != nil {
		t := p.LastInvokedAt.Format("2006-01-02T15:04:05.999999999Z07:00")
		out.LastInvokedAt = &t
	}
	// Surface declared integrations from the stored definition. Best-effort:
	// a malformed definition just leaves the field empty (the executor /
	// validators own reporting that elsewhere).
	if dsl, err := pipeline.Parse([]byte(p.DefinitionJSON)); err == nil {
		count := len(dsl.Steps)
		out.StepCount = &count
		out.IntegrationsRequired = dsl.NormalizedIntegrationsRequired()
		// The manifest is the heavier derived view — only compute + attach
		// it on detail responses (includeDefinition), where the caller is
		// already paying to parse + return the full definition.
		if includeDefinition {
			out.Manifest = dsl.ExtractManifest()
			out.Behavior = pipeline.DescribeBehavior(dsl)
		}
	}
	if includeDefinition {
		out.Definition = json.RawMessage(p.DefinitionJSON)
	}
	return out
}

// enrichPipelineListAuthorNames looks up the display name for each
// distinct author_agent_id in the response and stitches it back onto
// the matching rows. Best-effort: a SQL error or a missing agent
// just leaves AuthorAgentName empty.
func enrichPipelineListAuthorNames(ctx context.Context, db *sql.DB, logger *slog.Logger, rows []pipelineResponse) {
	if len(rows) == 0 {
		return
	}
	idSet := make(map[string]struct{})
	for _, r := range rows {
		if r.AuthorAgentID != "" {
			idSet[r.AuthorAgentID] = struct{}{}
		}
	}
	if len(idSet) == 0 {
		return
	}
	ids := make([]any, 0, len(idSet))
	placeholders := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
		placeholders = append(placeholders, "?")
	}
	// Exclude soft-deleted agents — same defensive scope as
	// lookupAgentSlugs. A name resolved through this enrichment is
	// shown to the user; surfacing the name of an agent the operator
	// removed would be confusing.
	q := `SELECT id, name FROM agents WHERE deleted_at IS NULL AND id IN (` + strings.Join(placeholders, ",") + `)`
	res, err := db.QueryContext(ctx, q, ids...)
	if err != nil {
		logger.Warn("pipeline list: author name lookup", "error", err)
		return
	}
	defer res.Close()
	names := make(map[string]string, len(idSet))
	scanErrors := 0
	for res.Next() {
		var id, name string
		if scanErr := res.Scan(&id, &name); scanErr != nil {
			scanErrors++
			continue
		}
		names[id] = name
	}
	// Iterator-level error after the loop catches driver-side
	// problems (broken connection, decode error mid-stream) that
	// res.Next() swallowed silently.
	if rowsErr := res.Err(); rowsErr != nil {
		logger.Warn("pipeline list: author name iterator", "error", rowsErr)
	}
	if scanErrors > 0 {
		logger.Warn("pipeline list: author name scans skipped", "count", scanErrors)
	}
	for i := range rows {
		if n, ok := names[rows[i].AuthorAgentID]; ok {
			rows[i].AuthorAgentName = n
		}
	}
}

// enrichPipelineListLinkedIssues counts issues bound to each pipeline
// via missions.routine_id and inlines up to 3 identifiers per routine
// so the UI can render a chip without a second fetch. Best-effort:
// SQL errors leave the counts at 0 rather than failing the request.
func enrichPipelineListLinkedIssues(ctx context.Context, db *sql.DB, logger *slog.Logger, workspaceID string, rows []pipelineResponse) {
	if len(rows) == 0 {
		return
	}
	idSet := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		idSet[r.ID] = struct{}{}
	}
	if len(idSet) == 0 {
		return
	}
	ids := make([]any, 0, len(idSet)+1)
	ids = append(ids, workspaceID)
	placeholders := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
		placeholders = append(placeholders, "?")
	}
	// Identifiers ordered by created_at DESC so the truncated set is
	// the *recent* bindings — those are the ones a user is likeliest
	// to want to revisit. The ROW_NUMBER trick keeps the list small
	// per routine_id.
	q := `
SELECT routine_id, identifier
FROM (
  SELECT routine_id, identifier,
    ROW_NUMBER() OVER (PARTITION BY routine_id ORDER BY created_at DESC) AS rn
  FROM missions
  WHERE workspace_id = ?
    AND routine_id IN (` + strings.Join(placeholders, ",") + `)
    AND identifier IS NOT NULL
)
WHERE rn <= 3
ORDER BY routine_id, rn`
	res, err := db.QueryContext(ctx, q, ids...)
	if err != nil {
		logger.Warn("pipeline list: linked issues lookup", "error", err)
		return
	}
	defer res.Close()
	type bucket struct {
		count       int
		identifiers []string
	}
	linked := make(map[string]*bucket)
	for res.Next() {
		var routineID, identifier string
		if scanErr := res.Scan(&routineID, &identifier); scanErr != nil {
			logger.Warn("pipeline list: scan linked issue", "error", scanErr)
			continue
		}
		b, ok := linked[routineID]
		if !ok {
			b = &bucket{}
			linked[routineID] = b
		}
		b.identifiers = append(b.identifiers, identifier)
	}
	// Second query to capture totals — the windowed query above caps
	// at 3 per routine, so we need a bare COUNT for the badge number.
	q2 := `SELECT routine_id, COUNT(*) FROM missions
		WHERE workspace_id = ? AND routine_id IN (` + strings.Join(placeholders, ",") + `)
		GROUP BY routine_id`
	res2, err := db.QueryContext(ctx, q2, ids...)
	if err != nil {
		logger.Warn("pipeline list: linked count lookup", "error", err)
		return
	}
	defer res2.Close()
	for res2.Next() {
		var routineID string
		var count int
		if scanErr := res2.Scan(&routineID, &count); scanErr != nil {
			continue
		}
		b, ok := linked[routineID]
		if !ok {
			b = &bucket{}
			linked[routineID] = b
		}
		b.count = count
	}
	for i := range rows {
		if b, ok := linked[rows[i].ID]; ok {
			rows[i].LinkedIssueCount = b.count
			rows[i].LinkedIssues = b.identifiers
		}
	}
}

// definitionHashHex delegates to the pipeline package's exported
// DefinitionHash so the save_token signer always agrees with the
// Store's stored hash. Single-source-of-truth — the previous separate
// implementation here could drift from store.go and silently break
// save_token verification.
func definitionHashHex(def []byte) string {
	return pipeline.DefinitionHash(def)
}

var pipelineErrorScrubber = scrubber.New()

// truncateErrorForList sanitizes an error_message before exposing it
// through the run-records list endpoint. Caller-supplied + executor-
// supplied error strings can carry: file paths, stack frames, half-
// rendered prompts that included secrets, full credential values
// that the must_not_contain gate didn't catch. The list view doesn't
// need that detail — operators drill into journal_entries via the
// /runs?include_steps=1 endpoint when they want the full picture.
func truncateErrorForList(s string) string {
	// Redact before truncating: cutting a credential first can defeat matching.
	s = pipelineErrorScrubber.Scrub(s)
	if s == "" {
		return ""
	}
	// First newline = stop. Keeps single-line summaries intact, drops
	// multi-line stack traces.
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	// Hard length cap. UTF-8 safe slice — walk back to a rune
	// boundary so we don't emit invalid bytes.
	const cap = 200
	if len(s) <= cap {
		return s
	}
	cut := cap
	for cut > 0 && cut > cap-4 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// automationProvenance recovers the automation that caused a run from the
// run's metadata_json, returning ("", "", "") when no rule did.
//
// Why this is read from metadata rather than a column: an automation parks a
// deferred run in pending_runs, and PendingRunDispatcher fires EVERY deferred
// run with triggered_via="schedule" (internal/pipeline/pending_dispatcher.go).
// The enum therefore reports a cron schedule and an automation identically.
// internal/automation's flusher writes the rule's identity into the pending
// run's metadata, which is the only place the distinction survives.
//
// metadata_json is an opaque, ROUTINE-WRITABLE scratchpad — a step can set
// {{ run.metadata.X }} — so nothing here may assume a shape. Unparseable
// metadata, missing keys and non-string values all yield empty results rather
// than an error: a malformed scratchpad on one row must not sink a list.
//
// AutomationName is the gate. A run is reported as rule-fired only when the
// rule's NAME is present and non-empty, so a cron run whose metadata happens
// to carry an unrelated key is never promoted to "started by a rule".
func automationProvenance(metadataJSON string) (id, name, eventType string) {
	if metadataJSON == "" || metadataJSON == "{}" {
		return "", "", ""
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &meta); err != nil {
		return "", "", ""
	}
	str := func(k string) string {
		s, _ := meta[k].(string)
		return s
	}
	name = str("automation_name")
	if name == "" {
		return "", "", ""
	}
	return str("automation_id"), name, str("trigger_event_type")
}

// parseSmallInt parses a small positive integer without pulling in
// strconv.Atoi for a single-digit pattern. Worth a few lines because
// it caps at 999 — enough for `limit` clamps without the overhead of
// full strconv error path, and explicit bounds in code.
func parseSmallInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, errors.New("non-digit")
		}
		n = n*10 + int(c-'0')
		if n > 9999 {
			return 0, errors.New("too large")
		}
	}
	return n, nil
}

// parseRFC3339 wraps time.Parse with both nano + plain RFC3339 so
// the body's last_test_run_at can survive whatever the sidecar
// happened to format. Returns the zero time + error on parse fail
// — callers treat that as "no fresh test run", which the store
// layer will then reject with ErrTestRunGateFailed.
func parseRFC3339(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// lookupAgentSlugs returns the set of agent slugs that exist in the
// given crew. Used by InternalSave's semantic-validation pass so
// pipelines referencing unknown agents are rejected before they hit
// the registry. Returns an empty (non-nil) set when the crew has no
// agents — pipeline.Validate distinguishes nil ("skip the check")
// from non-nil-but-empty ("crew has nothing").
func (h *PipelineHandler) lookupAgentSlugs(r *http.Request, crewID string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if crewID == "" {
		return out, nil
	}
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT slug FROM agents WHERE crew_id = ? AND deleted_at IS NULL`, crewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err == nil {
			out[slug] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}

// lookupPipelineSlugs returns the set of pipeline slugs already
// registered in the workspace. Used by InternalSave's semantic
// validation so call_pipeline references can be flagged when the
// target slug is unknown. The validator treats unknown targets as
// non-fatal (warn-shape) so a pair of related pipelines saved in
// one session can reference each other.
func (h *PipelineHandler) lookupPipelineSlugs(r *http.Request, workspaceID string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if workspaceID == "" {
		return out, nil
	}
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT slug FROM pipelines WHERE workspace_id = ? AND deleted_at IS NULL`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err == nil {
			out[slug] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}

// cycleResolver returns a closure that pipeline.CycleDetect uses to
// walk the call_pipeline graph. The closure loads the target
// pipeline's DSL from the workspace registry. Errors fall through
// as "unknown target" — CycleDetect explicitly tolerates that and
// stops walking the unreachable branch (no false positives).
func (h *PipelineHandler) cycleResolver(ctx context.Context, workspaceID string) func(slug string) (*pipeline.DSL, error) {
	return func(slug string) (*pipeline.DSL, error) {
		row, err := h.store.GetBySlug(ctx, workspaceID, slug)
		if err != nil {
			return nil, err
		}
		return pipeline.Parse([]byte(row.DefinitionJSON))
	}
}
