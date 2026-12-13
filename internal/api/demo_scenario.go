package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

const demoScenarioPath = "/api/v1/demo/scenarios"

// WithDemoScenarioEnvironment binds the route to one explicitly selected workspace ID.
func WithDemoScenarioEnvironment(getenv func(string) string) RouterOption {
	return func(r *Router) {
		env := getenv("CREWSHIP_ENV")
		if (env == "dev" || env == "development") && getenv("CREWSHIP_DEMO_SCENARIOS") == "1" {
			r.demoWorkspace = strings.TrimSpace(getenv("CREWSHIP_DEMO_WORKSPACE_ID"))
		}
	}
}

func (r *Router) demoScenario(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	if WorkspaceIDFromContext(ctx) != r.demoWorkspace {
		http.NotFound(w, req)
		return
	}
	if RoleFromContext(ctx) != "OWNER" || !canScope(ctx, "workspace:admin") {
		writeProblem(w, req, 403, "Forbidden")
		return
	}
	var input struct {
		Key     string `json:"key"`
		Version int    `json:"version"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 512))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || (input.Version != 1 && !(input.Key == "custom" && input.Version == 2)) {
		replyError(w, 400, "invalid scenario")
		return
	}
	switch input.Key {
	case "backup_incident", "provider_login", "system_notice":
		if !isInstanceAdmin(req, r.db) || !canScope(ctx, scopeInstanceAdmin) {
			writeProblem(w, req, 403, "Forbidden")
			return
		}
	case "digest", "run_needs_input", "destructive_op", "cost_threshold", "target_environment", "custom", "keeper_access_request", "memory_proposal", "issue_task_review", "missed_schedule", "paused_schedule", "automation_enqueue_failed", "chat_mailbox":
	default:
		replyError(w, 400, "unknown scenario")
		return
	}
	r.demoScenarioMu.Lock()
	defer r.demoScenarioMu.Unlock()
	correlation := generateCUID()
	audit := func(result string) error {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		notify, err := appendSettingsAudit(req, tx, r.journal, "demo.scenario", "demo_scenario", correlation, map[string]any{"key": input.Key, "version": input.Version, "result": result})
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if notify != nil {
			notify()
		}
		return nil
	}
	if err := audit("STARTED"); err != nil {
		replyInternalError(w, r.logger, "audit demo scenario", err)
		return
	}
	var status, id string
	var created bool
	var scenarioErr error
	switch input.Key {
	case "run_needs_input", "keeper_access_request":
		id, created, scenarioErr = r.demoInputRun(req, input.Key)
	case "issue_task_review":
		id, created, scenarioErr = r.demoTaskReview(req)
	case "automation_enqueue_failed":
		id, created, scenarioErr = r.demoAutomationFailure(inbox.WithInternalDelivery(ctx), UserFromContext(ctx).ID)
	case "backup_incident":
		id, created, scenarioErr = r.demoBackupIncident(ctx, UserFromContext(ctx).ID)
	case "provider_login":
		id, created, scenarioErr = r.demoExpiredLogin(ctx, UserFromContext(ctx).ID)
	case "system_notice":
		id, created, scenarioErr = r.verifyDemoJournal(ctx, UserFromContext(ctx).ID)
	case "missed_schedule", "paused_schedule":
		store := pipeline.NewStore(r.db)
		executor := pipeline.NewExecutor(store, pipeline.NewResolver(r.db), nil, r.Journal())
		sched := pipeline.NewPipelineScheduler(pipeline.NewScheduleStore(r.db), store, executor, r.logger)
		sched.SetEmitter(r.Journal())
		id, created, scenarioErr = sched.EnsureDemoSchedule(inbox.WithInternalDelivery(ctx), r.demoWorkspace, UserFromContext(ctx).ID, input.Key)
	case "memory_proposal":
		worker := consolidate.Consolidator{DB: r.db, Journal: r.Journal(), Logger: r.logger}
		id, created, scenarioErr = worker.EnsureDemoHandoffProposal(inbox.WithInternalDelivery(ctx), r.demoWorkspace, r.storagePath)
	case "chat_mailbox":
		id, created, scenarioErr = r.demoChatMailbox(ctx, UserFromContext(ctx).ID)
	case "digest":
		id, created, scenarioErr = inbox.EnsureWorkspaceDigest(ctx, r.db, r.logger, r.demoWorkspace)
	case "destructive_op", "cost_threshold", "target_environment", "custom":
		id, created, scenarioErr = r.requestDemoRelease(ctx, input.Key, UserFromContext(ctx).ID, input.Version)
	}
	switch {
	case errors.Is(scenarioErr, errDemoRunPending):
		status = "PENDING"
	case scenarioErr != nil:
		status = "FAILED"
	case id == "":
		status = "MISSING"
	case created:
		status = "CREATED"
	default:
		status = "EXISTING"
	}
	if err := audit(status); err != nil {
		replyInternalError(w, r.logger, "audit demo scenario result", err)
		return
	}
	if status == "PENDING" {
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusAccepted, map[string]any{"status": status, "key": input.Key, "started": created})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status, "key": input.Key, "id": id})
}
