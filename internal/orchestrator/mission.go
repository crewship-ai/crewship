package orchestrator

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/ws"
)

// TaskDispatcher runs an assignment for a given agent. Implemented by the
// AssignmentHandler in the api package to reuse credential loading, container
// management, and the orchestrator's RunAgentForAssignment flow.
type TaskDispatcher interface {
	DispatchAssignment(ctx context.Context, req DispatchRequest) error
}

// DispatchRequest contains everything needed to dispatch a mission task.
type DispatchRequest struct {
	AssignmentID string
	AgentID      string
	AgentSlug    string
	CrewID       string
	CrewSlug     string
	WorkspaceID  string
	ChatID       string // mission ID used as pseudo-chat for grouping
	Task         string
	TraceID      string // mission trace ID for end-to-end observability
	MissionID    string
	LeadPlanning bool // when true, dispatch as LEAD with sidecar (for task planning phase)

	// Creator attribution ([4], #810). Copied from the mission's v129
	// columns (author_agent_id / created_by_user_id) so the run record +
	// journal attribute the work to whoever reported it, not just the
	// executing agent. Both empty for legacy missions with no creator.
	CreatedByUserID string
	AuthorAgentID   string
}

// MissionEngine manages the lifecycle of missions and their tasks.
// It bridges the mission model (DB) with the assignment system (orchestrator)
// by resolving task dependencies, scheduling ready tasks, and tracking completion.
type MissionEngine struct {
	db         *sql.DB
	orch       *Orchestrator
	hub        *ws.Hub
	pw         *ProgressWriter
	lc         *LoopController
	dispatcher TaskDispatcher
	logger     *slog.Logger

	mu       sync.Mutex
	active   map[string]*missionState // missionID -> state
	stopping bool

	// Circuit breaker: tracks consecutive failures per agent
	cbMu     sync.Mutex
	failures map[string]int // agentID -> consecutive failure count

	// loadTasksHook, when set, is called on every loadTasks execution. Nil
	// in production; tests use it to lock down the query count per tick
	// (e.g. scheduleReadyTasks must issue loadTasks exactly once — #1255
	// item 4) so a future edit can't silently reintroduce a redundant load.
	loadTasksHook func()
}

// ErrInvalidTaskStatus is returned when a task is not in the expected status for an operation.
var ErrInvalidTaskStatus = errors.New("invalid task status")

// EscalationConfig holds tiered escalation thresholds per crew.
type EscalationConfig struct {
	AutoApproveThreshold float64 `json:"auto_approve_threshold"`
	NotifyThreshold      float64 `json:"notify_threshold"`
	RequireApprovalBelow float64 `json:"require_approval_below"`
}

const (
	circuitBreakerThreshold = 3 // consecutive failures before tripping
	maxResultSummaryLen     = 8000
	maxBriefTotalLen        = 32000 // total brief size cap (bytes) to avoid LLM token budget issues
	maxDepOutputLen         = 4000  // per-dependency output truncation
)

// HandoffData represents parsed structured handoff from an agent's output.
type HandoffData struct {
	Summary    string `json:"summary"`
	Confidence string `json:"confidence"` // low, medium, high
	Artifacts  string `json:"artifacts"`
	// Outcome is the §9.6 routing decision (work package B6, #2349) — the
	// HANDOFF block's own field, not a second block. Raw/unnormalized as
	// the model wrote it; callers resolve it through NormalizeOutcome
	// (outcome.go) before trusting it as one of the seven valid values.
	Outcome string `json:"outcome,omitempty"`
	Parsed  bool   `json:"parsed"` // true if handoff block was found
}

// ParseHandoff extracts structured handoff data from an agent's result summary.
// Looks for ---HANDOFF--- ... ---END HANDOFF--- block at the end of the output.
func ParseHandoff(resultSummary string) HandoffData {
	return parseHandoff(resultSummary)
}

func parseHandoff(resultSummary string) HandoffData {
	const startMarker = "---HANDOFF---"
	const endMarker = "---END HANDOFF---"

	startIdx := strings.LastIndex(resultSummary, startMarker)
	if startIdx < 0 {
		return HandoffData{Parsed: false}
	}
	endIdx := strings.Index(resultSummary[startIdx:], endMarker)
	if endIdx < 0 {
		return HandoffData{Parsed: false}
	}

	block := resultSummary[startIdx+len(startMarker) : startIdx+endIdx]
	hd := HandoffData{}

	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "summary:") {
			hd.Summary = strings.TrimSpace(strings.TrimPrefix(line, "summary:"))
		} else if strings.HasPrefix(line, "confidence:") {
			hd.Confidence = strings.TrimSpace(strings.TrimPrefix(line, "confidence:"))
		} else if strings.HasPrefix(line, "artifacts:") {
			hd.Artifacts = strings.TrimSpace(strings.TrimPrefix(line, "artifacts:"))
		} else if v, ok := cutPrefixFold(line, "outcome:"); ok {
			// Case-insensitive unlike the three fields above (matches
			// CHECKPOINT's own "outcome:" field, checkpoint.go): a model
			// that writes "Outcome:" here has a real, consequential
			// downstream effect if the line is missed — DeriveOutcome
			// (outcome.go) reads a silently-unparsed outcome as "not
			// reported" and defaults the whole run to FAILED — unlike a
			// missed summary/confidence, which only affects Parsed.
			hd.Outcome = v
		}
	}

	// Require summary and confidence for a valid handoff — partial blocks
	// (e.g. summary-only) are treated as unparsed so callers don't skip review.
	// Outcome is NOT required for Parsed: it is a newer field (B6) than the
	// compliance metric §11.3 tracks, and a HANDOFF block missing only
	// outcome is exactly the "absent outcome" case DeriveOutcome defaults
	// to FAILED for, not a malformed block.
	hd.Parsed = hd.Summary != "" && hd.Confidence != ""
	return hd
}

// SetDispatcher registers the assignment dispatcher.
func (e *MissionEngine) SetDispatcher(d TaskDispatcher) {
	e.dispatcher = d
}

type missionState struct {
	ID                 string
	Title              string
	CrewID             string
	CrewSlug           string
	LeadAgentID        string
	TraceID            string
	WorkspaceID        string
	AuthorAgentID      string // v129 mission creator attribution ([4], #810)
	CreatedByUserID    string // v129 mission creator attribution ([4], #810)
	cancel             context.CancelFunc
	planningDispatched bool // true after lead planning dispatch (prevents re-dispatch)
}

// NewMissionEngine creates a MissionEngine that coordinates multi-agent mission
// execution, dispatching tasks to agents and tracking progress.
func NewMissionEngine(db *sql.DB, orch *Orchestrator, hub *ws.Hub, logger *slog.Logger) *MissionEngine {
	pw := NewProgressWriter()
	return &MissionEngine{
		db:       db,
		orch:     orch,
		hub:      hub,
		pw:       pw,
		lc:       NewLoopController(db, pw, logger),
		logger:   logger,
		active:   make(map[string]*missionState),
		failures: make(map[string]int),
	}
}

// MissionTaskDef represents a task definition from a mission plan.
type MissionTaskDef struct {
	Title         string   `json:"title"`
	Description   string   `json:"description,omitempty"`
	AgentSlug     string   `json:"agent"`
	Order         int      `json:"order"`
	DependsOn     []string `json:"depends_on,omitempty"`
	MaxIterations *int     `json:"max_iterations,omitempty"`
}

// MissionPlan is the structured plan created by the lead agent.
type MissionPlan struct {
	Tasks []MissionTaskDef `json:"tasks"`
}

// TaskInfo holds task data read from the database for scheduling decisions.
type TaskInfo struct {
	ID              string
	MissionID       string
	AssignedAgentID *string
	AgentSlug       *string
	Title           string
	Description     *string
	Status          string
	TaskOrder       int
	DependsOn       string // JSON array of task IDs
	Iteration       int
	MaxIterations   *int
	ResultSummary   *string // populated for completed tasks (context propagation)
}

// StartMission begins orchestrating a mission that is in IN_PROGRESS status.
// It resolves ready tasks and schedules them as assignments.
//
// Idempotent: starting a mission that already has a live orchestration loop
// is a successful no-op. Callers race legitimately — the boot-time re-attach
// scan (ReattachInProgressMissions) and the API start handlers can both ask
// for the same mission; whoever loses the race must not surface an error,
// because the desired state (a loop driving the mission) already holds.
func (e *MissionEngine) StartMission(ctx context.Context, missionID string) error {
	e.mu.Lock()
	if e.stopping {
		e.mu.Unlock()
		return fmt.Errorf("mission engine is shutting down")
	}
	if _, exists := e.active[missionID]; exists {
		e.mu.Unlock()
		e.logger.Debug("mission already active — StartMission is a no-op", "mission_id", missionID)
		return nil
	}
	// Insert sentinel to prevent concurrent starts (TOCTOU race)
	e.active[missionID] = &missionState{ID: missionID}
	e.mu.Unlock()

	var ms missionState
	var crewSlug string
	var authorAgentID, createdByUserID sql.NullString
	err := e.db.QueryRowContext(ctx, `
		SELECT m.id, m.title, m.crew_id, m.lead_agent_id, m.trace_id, m.workspace_id, c.slug,
		       m.author_agent_id, m.created_by_user_id
		FROM missions m
		JOIN crews c ON c.id = m.crew_id
		WHERE m.id = ?`, missionID).Scan(
		&ms.ID, &ms.Title, &ms.CrewID, &ms.LeadAgentID, &ms.TraceID, &ms.WorkspaceID, &crewSlug,
		&authorAgentID, &createdByUserID,
	)
	if err != nil {
		e.mu.Lock()
		delete(e.active, missionID)
		e.mu.Unlock()
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("mission not found: %s", missionID)
		}
		return fmt.Errorf("load mission: %w", err)
	}
	ms.CrewSlug = crewSlug
	ms.AuthorAgentID = authorAgentID.String
	ms.CreatedByUserID = createdByUserID.String

	mCtx, cancel := context.WithCancel(ctx)
	ms.cancel = cancel

	e.mu.Lock()
	e.active[missionID] = &ms
	e.mu.Unlock()

	e.logger.Info("mission started", "mission_id", missionID, "crew", crewSlug)
	e.pw.WriteEvent(ms.TraceID, ms.CrewSlug, ProgressEvent{
		Type:      "mission_started",
		MissionID: missionID,
	})
	e.broadcastMissionStatus(&ms, "STARTED")

	go e.runMissionLoop(mCtx, &ms)
	return nil
}

// StopMission cancels an active mission's orchestration loop.
func (e *MissionEngine) StopMission(missionID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ms, ok := e.active[missionID]; ok && ms != nil {
		if ms.cancel != nil {
			ms.cancel()
		}
		delete(e.active, missionID)
		e.logger.Info("mission stopped", "mission_id", missionID)
	}
}

// Shutdown stops all active missions gracefully.
func (e *MissionEngine) Shutdown() {
	e.mu.Lock()
	e.stopping = true
	for id, ms := range e.active {
		ms.cancel()
		delete(e.active, id)
	}
	e.mu.Unlock()
	e.logger.Info("mission engine shut down")
}

// runMissionLoop is the main orchestration loop for a single mission.
// It periodically checks for ready tasks and schedules them.
func (e *MissionEngine) runMissionLoop(ctx context.Context, ms *missionState) {
	// One recording spans planning, concurrent workers, and Lead review. A
	// worker finishing must not terminate the issue's shared chat stream.
	if e.hub != nil {
		stream := e.hub.BeginSessionRun(ms.ID)
		defer func() { stream.Emit(ws.ChatEvent{Type: "done"}); stream.End() }()
	}

	defer func() {
		// A mission has no time limit of its own. When the caller's context
		// has one and it passed, mark the mission as FAILED
		if ctx.Err() == context.DeadlineExceeded {
			e.logger.Warn("mission timed out", "mission_id", ms.ID)
			// Cancellation must not discard finalization or its trace/auth
			// values. This deferred path runs outside the tick's writer, so
			// it must wait for a backup window before changing protected rows.
			err := quiesce.Do(context.WithoutCancel(ctx), func(cleanCtx context.Context) error {
				return e.finalizeMission(cleanCtx, ms, "FAILED", "mission_timeout")
			})
			if err != nil {
				e.logger.Error("mission timeout cleanup failed", "mission_id", ms.ID, "error", err)
			}
		}
		e.mu.Lock()
		delete(e.active, ms.ID)
		e.mu.Unlock()
	}()

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	heldLogged := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The instance queue hold (left by `crewship recover`) stops
			// every dispatch a tick could start: lead planning, ready
			// tasks and issue executions. The mission stays as it is and
			// picks up on the first tick after `holds resume queue`.
			if queueHeld() {
				if !heldLogged {
					e.logger.Info("mission is waiting for the instance queue hold to be resumed", "mission_id", ms.ID)
					heldLogged = true
				}
				continue
			}
			heldLogged = false
			// One tick is one writer in the backup's quiet window barrier: a
			// window waits for a tick in progress, and no tick runs while one
			// is closing or held — the mission picks up on the first tick after
			// release. Dispatches a tick starts are admitted runs (StartRun), so
			// the window counts them as busy until they return.
			wr, ok := quiesce.Enter(ctx)
			if !ok {
				continue
			}
			stop := func() bool {
				defer wr.Leave()
				return e.missionTick(wr.Context(), ms)
			}()
			if stop {
				return
			}
		}
	}
}

// missionTick is one pass of the orchestration loop. It reports whether the
// loop should stop.
func (e *MissionEngine) missionTick(ctx context.Context, ms *missionState) (stop bool) {
	status, err := e.getMissionStatus(ctx, ms.ID)
	if err != nil {
		e.logger.Error("check mission status", "mission_id", ms.ID, "error", err)
		return false
	}

	if status == "REVIEW" {
		var active bool
		err := e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_executions
			WHERE mission_id=? AND stage IN ('working','reviewing'))`, ms.ID).Scan(&active)
		if err != nil {
			e.logger.Error("check execution under client review", "mission_id", ms.ID, "error", err)
			return false
		}
		if !active {
			return true
		}
	}
	// Mission is no longer in progress -- stop orchestrating
	if status != "IN_PROGRESS" && status != "REVIEW" {
		e.logger.Info("mission no longer in progress", "mission_id", ms.ID, "status", status)
		return true
	}

	// Fence stale revisions before dispatching another task, not after.
	executionHandled, executionErr := e.checkIssueExecution(ctx, ms)
	if executionErr != nil {
		e.logger.Error("issue execution tick", "error", executionErr)
		return false
	}
	if executionHandled {
		current, err := e.getMissionStatus(ctx, ms.ID)
		if err != nil || (current != "IN_PROGRESS" && current != "REVIEW") {
			return false
		}
		status = current
	}

	// Lead planning phase: if mission has 0 tasks, dispatch to lead
	// so they can plan and create tasks autonomously.
	e.mu.Lock()
	alreadyPlanning := ms.planningDispatched
	e.mu.Unlock()
	if !alreadyPlanning {
		var boundRoutine bool
		err := e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_executions WHERE mission_id=? AND routine_run_id IS NOT NULL AND stage IN ('working','reviewing'))`, ms.ID).Scan(&boundRoutine)
		if err != nil {
			e.logger.Error("check issue routine", "error", err)
			return false
		}
		if boundRoutine {
			alreadyPlanning = true
			e.mu.Lock()
			ms.planningDispatched = true
			e.mu.Unlock()
		}
	}

	if !alreadyPlanning {
		taskCount, countErr := e.countTasks(ctx, ms.ID)
		if countErr != nil {
			e.logger.Error("count tasks", "mission_id", ms.ID, "error", countErr)
		} else if taskCount == 0 {
			if planErr := e.dispatchLeadPlanning(ctx, ms); planErr != nil {
				// A deferral is a wait, not a breakage: the lead is
				// held for an operator and dispatchLeadPlanning wrote
				// nothing. Logging it at ERROR every three seconds
				// was how a standing hold read as a broken instance.
				if isDeferredDispatch(planErr) {
					e.logger.Info("lead planning is waiting for an operator",
						"mission_id", ms.ID, "reason", planErr.Error())
				} else {
					e.logger.Error("lead planning failed", "mission_id", ms.ID, "error", planErr)
				}
			} else {
				e.mu.Lock()
				ms.planningDispatched = true
				e.mu.Unlock()
			}
			return false // wait for lead to create tasks
		}
	}

	if err := e.scheduleReadyTasks(ctx, ms, status == "REVIEW"); err != nil {
		e.logger.Error("schedule ready tasks", "mission_id", ms.ID, "error", err)
	}
	if status == "REVIEW" {
		// The issue execution settles review. General mission completion and
		// deadlock detection must not overwrite its client review status.
		return false
	}

	// Load the post-schedule task snapshot once and share it with
	// both the completion and deadlock checks. They are read-only
	// over mission_tasks and run back-to-back, so a single query
	// replaces the two they each previously issued every tick.
	tasks, tasksErr := e.loadTasks(ctx, ms.ID)
	if tasksErr != nil {
		e.logger.Error("load tasks for tick", "mission_id", ms.ID, "error", tasksErr)
		return false
	}

	if !executionHandled {
		if err := e.checkMissionCompletionWithTasks(ctx, ms, tasks); err != nil {
			e.logger.Error("check mission completion", "mission_id", ms.ID, "error", err)
		}
	}

	// Deadlock detection: all tasks BLOCKED with nothing making progress
	if deadlockFromTasks(tasks) {
		e.logger.Error("deadlock detected — all tasks BLOCKED with no progress possible",
			"mission_id", ms.ID)
		now := time.Now().UTC().Format(time.RFC3339)
		// Audit #481 follow-up: ctx is still live here (we're
		// inside the active loop tick) but the FAILED write
		// must NOT be cancelled by an inbound shutdown -- the
		// deadlock annotation belongs in the record even if
		// the engine is going down. WithoutCancel keeps trace
		// continuity while shedding cancellation.
		e.db.ExecContext(context.WithoutCancel(ctx),
			`UPDATE missions SET status = 'FAILED', updated_at = ?, completed_at = ? WHERE id = ? AND status = 'IN_PROGRESS'`,
			now, now, ms.ID)
		e.broadcastMissionStatus(ms, "FAILED")
		e.pw.WriteEvent(ms.TraceID, ms.CrewSlug, ProgressEvent{
			Type:      "mission_deadlock",
			MissionID: ms.ID,
		})
		return true
	}
	return false
}

func (e *MissionEngine) updateTaskStatus(ctx context.Context, ms *missionState, taskID, status, errMsg string) {
	now := time.Now().UTC().Format(time.RFC3339)
	query := `UPDATE mission_tasks SET status = ?, updated_at = ?`
	args := []interface{}{status, now}
	if errMsg != "" {
		query += `, error_message = ?`
		args = append(args, errMsg)
	}
	if status == "COMPLETED" || status == "FAILED" || status == "SKIPPED" {
		query += `, completed_at = ?`
		args = append(args, now)
	}
	query += ` WHERE id = ?`
	args = append(args, taskID)
	if _, err := e.db.ExecContext(ctx, query, args...); err != nil {
		e.logger.Error("update task status", "task_id", taskID, "error", err)
	}
	e.broadcastTaskStatus(ms, taskID, status)
}

func (e *MissionEngine) getMissionStatus(ctx context.Context, missionID string) (string, error) {
	var status string
	err := e.db.QueryRowContext(ctx, `SELECT status FROM missions WHERE id = ?`, missionID).Scan(&status)
	return status, err
}

func (e *MissionEngine) loadTasks(ctx context.Context, missionID string) ([]TaskInfo, error) {
	if e.loadTasksHook != nil {
		e.loadTasksHook()
	}
	rows, err := e.db.QueryContext(ctx, `
		SELECT mt.id, mt.mission_id, mt.assigned_agent_id, a.slug, mt.title, mt.description,
		       mt.status, mt.task_order, mt.depends_on, COALESCE(mt.iteration, 1),
		       mt.max_iterations, mt.result_summary
		FROM mission_tasks mt
		LEFT JOIN agents a ON a.id = mt.assigned_agent_id
		WHERE mt.mission_id = ?
		ORDER BY mt.task_order ASC`, missionID)
	if err != nil {
		return nil, fmt.Errorf("query tasks: %w", err)
	}
	defer rows.Close()

	var tasks []TaskInfo
	for rows.Next() {
		var t TaskInfo
		if err := rows.Scan(&t.ID, &t.MissionID, &t.AssignedAgentID, &t.AgentSlug,
			&t.Title, &t.Description, &t.Status, &t.TaskOrder, &t.DependsOn,
			&t.Iteration, &t.MaxIterations, &t.ResultSummary); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func (e *MissionEngine) broadcastTaskStatus(ms *missionState, taskID, status string) {
	e.hub.BroadcastChannel("mission", ms.ID, "task.status",
		map[string]string{"id": taskID, "status": status})
	e.hub.BroadcastWorkspace(ms.WorkspaceID, "task.updated",
		map[string]string{"id": taskID, "mission_id": ms.ID, "status": status})
}

func (e *MissionEngine) broadcastMissionStatus(ms *missionState, status string) {
	e.hub.BroadcastChannel("mission", ms.ID, "mission.status",
		map[string]string{"id": ms.ID, "title": ms.Title, "status": status})
	e.hub.BroadcastWorkspace(ms.WorkspaceID, "mission.updated",
		map[string]string{"id": ms.ID, "crew_id": ms.CrewID, "title": ms.Title, "status": status})
}

// finalizeMission saves the terminal status before publishing the transition.
// A deadline also stops a REVIEW issue while its execution is still active.
func (e *MissionEngine) finalizeMission(ctx context.Context, ms *missionState, newStatus, eventType string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	deadline := eventType == "mission_timeout"
	result, err := tx.ExecContext(ctx, `UPDATE missions SET status = ?, completed_at = ?, updated_at = ?
		WHERE id = ? AND (status = 'IN_PROGRESS' OR (? AND status = 'REVIEW' AND EXISTS (
			SELECT 1 FROM issue_executions WHERE mission_id = missions.id AND stage IN ('working','reviewing')
		)))`, newStatus, now, now, ms.ID, deadline)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	if deadline {
		if _, err = tx.ExecContext(ctx, `UPDATE mission_tasks SET status = 'FAILED',
			error_message = 'mission timed out', updated_at = ?, completed_at = ?
			WHERE mission_id = ? AND status = 'AWAITING_APPROVAL'`, now, now, ms.ID); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	e.broadcastMissionStatus(ms, newStatus)
	e.pw.WriteEvent(ms.TraceID, ms.CrewSlug, ProgressEvent{
		Type:      eventType,
		MissionID: ms.ID,
	})
	return nil
}

// countTasks returns the number of tasks in a mission.
func (e *MissionEngine) countTasks(ctx context.Context, missionID string) (int, error) {
	var count int
	err := e.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM mission_tasks WHERE mission_id = ?`, missionID).Scan(&count)
	return count, err
}

func parseDependsOn(raw string) ([]string, error) {
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var deps []string
	if err := json.Unmarshal([]byte(raw), &deps); err != nil {
		return nil, err
	}
	return deps, nil
}

func generateID() string {
	b := make([]byte, 8)
	if _, err := crand.Read(b); err != nil {
		return fmt.Sprintf("m_%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("m_%x%x", time.Now().UnixMilli(), b[:6])
}

// admitDispatch admits an assignment dispatch as a run of the backup's quiet
// window before its goroutine starts, so a window that closes while the
// goroutine is being scheduled still counts it. Inside a tick (a writer in
// the gate) the admission is immediate; otherwise the goroutine waits out an
// open window before it dispatches. The returned func runs in the goroutine:
// it yields the context to dispatch with and the func that ends the
// admission.
func admitDispatch(ctx context.Context) func() (context.Context, func()) {
	if adm, ok := quiesce.StartRun(ctx); ok {
		return func() (context.Context, func()) { return adm.Context(), adm.Done }
	}
	return func() (context.Context, func()) {
		adm, err := quiesce.StartRunWait(ctx)
		if err != nil {
			return ctx, func() {}
		}
		return adm.Context(), adm.Done
	}
}
