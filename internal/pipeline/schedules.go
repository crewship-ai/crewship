package pipeline

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/leader"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/triggerauthor"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Schedule is one cron trigger for a saved pipeline. Bound to a
// pipeline by ID (not slug) so renames don't break schedules.
//
// TargetVersion=nil means "always run head_version"; an explicit
// version pins production schedules so an agent edit can't
// accidentally change what the 8 AM run does.
type Schedule struct {
	authors               cronOrigin
	CreateReplayed        bool   `json:"-"` // Set only on a matching create receipt, never stored.
	ChatOriginID          string `json:"-"` // Server-owned inherited chat authority; never authored metadata.
	ID                    string
	WorkspaceID           string
	Name                  string
	TargetPipelineID      string
	TargetPipelineVersion *int // nil = latest
	CronExpr              string
	Timezone              string
	InputsJSON            string // raw JSON; parsed lazily at fire time
	Enabled               bool
	LastRunAt             *time.Time
	// LastStatus is the outcome of the last main-routine occurrence:
	//   COMPLETED — run finished successfully
	//   FAILED    — run errored (a MANAGER inbox alert was raised)
	//   SKIPPED   — capacity, catch-up policy, inactive target or skip-when-busy
	//   QUEUED    — an occurrence was accepted to wait for capacity
	//   NEEDS_APPROVAL — nobody approved the version, so nothing ran, or not
	//               that of a routine it calls, so the run failed; the
	//               schedule stays on and runs again once somebody does
	//   CHECK_FAILED — nobody could tell whether the routine may start, so
	//               nothing ran; the circuit breaker does not count it
	//   WAITING   — run parked on a human approval gate (healthy,
	//               non-terminal; resumes when the approval lands)
	//   DEDUPED   — a re-fire of the same occurrence hit the idempotency
	//               chokepoint; the original run owns the result (healthy)
	LastStatus string
	// LastSkipReason describes that historical SKIPPED outcome. Empty means
	// unknown (legacy), and every later main outcome replaces or clears it.
	LastSkipReason string
	LastRunID      string
	NextRunAt      *time.Time

	// Wake gate. When WakePipelineID is set, each cron tick first
	// runs that (agentless — enforced at API save time) probe
	// routine; the main routine fires only when the probe's final
	// output is truthy (same falsey rule as step `if:`). Telemetry
	// is kept apart from last_run_* so "checked 96×, woke 3×" is
	// visible without conflating probe ticks with real runs.
	WakePipelineID string
	WakeInputsJSON string // raw JSON; parsed lazily at fire time
	WakeCheckCount int
	WakeFireCount  int
	LastWakeAt     *time.Time
	LastWakeStatus string // WOKE | SKIPPED | ERROR | HELD
	// WakeFailClosed flips the probe-failure default (#1372). When false
	// (default), a probe that errors / returns nil / finishes
	// non-COMPLETED fails OPEN — the main routine fires anyway and the
	// tick records ERROR. When true, that same non-affirmative outcome
	// HOLDS the run (records HELD): a broken or tampered probe can no
	// longer be the thing that triggers an unattended autonomous run.
	WakeFailClosed bool

	// CatchupPolicy governs what happens when the schedule was overdue by
	// MORE THAN ONE cron occurrence — scheduler downtime, a long disable/
	// re-enable gap, etc (#1422 item 2). One of CatchupSkip / CatchupOnce
	// (default) / CatchupAll. Only consulted for a schedule WITHOUT a wake
	// gate — a gate is evaluated live per tick by design, never backdated
	// for historical occurrences, so a gated schedule always behaves like
	// CatchupOnce regardless of this field.
	CatchupPolicy string
	// LastMissedCount is how many occurrences beyond the ones that
	// actually fired were dropped on the most recent tick (0 when the
	// schedule is current, or once a backlog has fully drained).
	// Telemetry only — never governs behaviour.
	LastMissedCount int

	// SpreadSeconds is the optional fire-time spread window (0 = off).
	// SpreadOffsetSeconds is this schedule's stable offset inside it, derived
	// from the id; the schedule is picked up at NextRunAt + that offset. See
	// schedules_spread.go.
	SpreadSeconds       int
	SpreadOffsetSeconds int

	// Circuit breaker (#1405). ConsecutiveFailures counts back-to-back
	// FAILED main-routine fires; a COMPLETED fire resets it to 0.
	// MaxConsecutiveFailures is the per-schedule trip threshold (default
	// defaultMaxConsecutiveFailures). Once ConsecutiveFailures reaches
	// the threshold the schedule is disabled with DisabledReason set to
	// scheduleDisabledReasonCircuitBreaker, a journal event fires, and a
	// single actionable alert lands in the MANAGER inbox. Re-enabling
	// (Save with Enabled transitioning false→true) resets both.
	ConsecutiveFailures    int
	MaxConsecutiveFailures int
	DisabledReason         string

	// Activation is "" for an ordinary schedule (active or disabled for an
	// ordinary reason) or TriggerActivationDraft when it was created via
	// atomic routine authoring with activation="draft" and is still
	// awaiting its first MANAGER sign-off (B8, #2359). Distinct from
	// DisabledReason so a draft is never mistaken for a routine the
	// circuit breaker or an admin killed. ActivateSchedule clears it back
	// to "" and flips Enabled to true in the same request that resolves
	// the review item.
	Activation string

	// CreatorKind / CreatorUserID say who created or last saved the
	// schedule (#5339): ScheduleCreatorHuman with that person's id, or
	// ScheduleCreatorAgent (an agent or any internal path). "" means unknown
	// (a schedule saved before the creator was recorded). Only a schedule a
	// person saved can give its routine runs artifact access, and that
	// person's standing is re-checked at every run.
	CreatorKind   string
	CreatorUserID string
	// CreatorSetAt is when the creator was last written (RFC3339Nano, ""
	// when unknown). A revocation of the creator's access after it voids
	// the vouching.
	CreatorSetAt string
	// CreatorSetup depends on CreatorKind. For a human it is the digest of what
	// the schedule ran when they vouched for it (ScheduleSetup). For an agent it
	// vouches for nothing: it is what a person can change without becoming the
	// creator (agentScheduleSetup), or changedByPerson. "" when unknown.
	CreatorSetup string
	// CreatorMemberID is the workspace_members row the person creator held
	// when they saved it; leaving and rejoining does not restore it.
	CreatorMemberID string

	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time
}

// Historical main-schedule skip causes (#4490). Separate from wake telemetry,
// artifact standing reasons and the routine's current lifecycle.
const (
	ScheduleSkipCapacity = "capacity"
	ScheduleSkipCatchup  = "catchup"
	ScheduleSkipInactive = "inactive"
	ScheduleSkipBusy     = "busy"

	// ScheduleNeedsApproval is the last status of a schedule whose version
	// nobody approved. It is neither a failure nor a skip.
	ScheduleNeedsApproval = "NEEDS_APPROVAL"
	// ScheduleCheckFailed is the last status of a schedule for which nobody
	// could tell whether its routine may start. Nothing started, and it says
	// nothing about the routine.
	ScheduleCheckFailed = "CHECK_FAILED"

	// scheduleCheckRetries bounds how many ticks try one occurrence again while
	// the database is busy.
	scheduleCheckRetries = 5
)

// Schedule creator kinds (pipeline_schedules.creator_kind, #5339).
const (
	ScheduleCreatorHuman = "human"
	ScheduleCreatorAgent = "agent"
)

// scheduleCreatorRow is a creator as stored: kind, user, the person's
// workspace membership row at the time they saved (so leaving and rejoining
// the workspace does not restore their vouching), and when it was set.
type scheduleCreatorRow struct{ kind, user, member, setAt any }

// resolveScheduleCreator normalises a creator for storage through x (so a
// caller inside a tx sees its own writes): a human needs a user id and a
// current membership of the workspace, an agent never carries one, and
// anything else is unknown (all NULL).
func resolveScheduleCreator(ctx context.Context, x sqlExecQuerier, workspaceID, kind, userID string) (scheduleCreatorRow, error) {
	now := tsformat.Format(time.Now().UTC())
	switch {
	case kind == ScheduleCreatorHuman && userID != "":
		var member string
		err := x.QueryRowContext(ctx, `SELECT id FROM workspace_members WHERE workspace_id=? AND user_id=?`, workspaceID, userID).Scan(&member)
		if errors.Is(err, sql.ErrNoRows) {
			return scheduleCreatorRow{}, nil
		}
		if err != nil {
			return scheduleCreatorRow{}, fmt.Errorf("schedule creator membership: %w", err)
		}
		return scheduleCreatorRow{kind, userID, member, now}, nil
	case kind == ScheduleCreatorAgent:
		return scheduleCreatorRow{kind: kind, setAt: now}, nil
	}
	return scheduleCreatorRow{}, nil
}

// Trigger activation states (B8, #2359). TriggerActivationActive is the
// zero value — most triggers never carry an explicit activation state at
// all — spelled out so callers can compare against a name instead of "".
const (
	TriggerActivationActive = ""
	TriggerActivationDraft  = "draft"
)

// defaultMaxConsecutiveFailures is the trip threshold used when a
// schedule doesn't specify its own MaxConsecutiveFailures (zero/negative
// on create, or a pre-migration row).
const defaultMaxConsecutiveFailures = 5

// scheduleDisabledReasonCircuitBreaker is the DisabledReason value set
// when the circuit breaker (not an operator, not a bad cron expr)
// disables a schedule. Surfaced verbatim by the CLI (`schedules list` /
// `routine doctor`) so an operator can tell at a glance why a schedule
// went dark.
const scheduleDisabledReasonCircuitBreaker = "circuit_breaker"

// Wake check outcomes recorded in pipeline_schedules.last_wake_status.
const (
	WakeStatusWoke    = "WOKE"    // probe truthy (or absent) — main routine fired
	WakeStatusSkipped = "SKIPPED" // probe falsey — tick skipped, no main run
	WakeStatusError   = "ERROR"   // probe failed, fail-OPEN gate — main routine fired anyway
	WakeStatusHeld    = "HELD"    // probe failed, fail-CLOSED gate — run held, no main run (#1372)
)

// Missed-run catch-up policies (pipeline_schedules.catchup_policy, #1422
// item 2). See Schedule.CatchupPolicy.
const (
	CatchupSkip = "skip" // fire nothing for the backlog; just resume from the next future occurrence
	CatchupOnce = "once" // default — fire exactly once for the backlog (unchanged pre-#1422 behaviour)
	CatchupAll  = "all"  // fire once per missed occurrence, oldest first (capped — see maxCatchupFireOccurrences)
)

// validCatchupPolicies is used by Save to reject typos loudly instead of
// silently falling back to a default the caller didn't ask for.
var validCatchupPolicies = map[string]bool{
	CatchupSkip: true, CatchupOnce: true, CatchupAll: true,
}

// SaveScheduleInput is the payload for ScheduleStore.Save.
type SaveScheduleInput struct {
	// CreateKey is scoped to the caller by the API. ID remains update-only.
	CreateKey             string `json:"-"`
	ChatOriginID          string `json:"-"` // Server-owned inherited chat authority; never authored metadata.
	ID                    string // "" = create; non-empty = update
	WorkspaceID           string
	Name                  string
	TargetPipelineID      string
	TargetPipelineVersion *int
	CronExpr              string
	Timezone              string
	Inputs                map[string]any
	Enabled               bool
	// WakePipelineID enables the wake gate ("" = no gate; on update,
	// "" clears an existing gate — whole-row replace semantics, same
	// as every other field here). The API layer validates the target
	// exists, is agentless, and isn't the schedule's own routine; the
	// store persists what it's given.
	WakePipelineID string
	WakeInputs     map[string]any
	// WakeFailClosed opts the gate into fail-closed probe-failure
	// handling (#1372). Ignored when WakePipelineID is empty (no gate).
	WakeFailClosed bool
	// CatchupPolicy — see Schedule.CatchupPolicy. Empty defaults to
	// CatchupOnce (today's unchanged behaviour).
	CatchupPolicy string
	// SpreadSeconds — see Schedule.SpreadSeconds. Whole-row replace on
	// update, like every other field here (the API layer merges absent
	// requests with the stored value). 0 = no spread.
	SpreadSeconds int
	// MaxConsecutiveFailures overrides the circuit breaker's trip
	// threshold (#1405). <= 0 means "use defaultMaxConsecutiveFailures" —
	// on create that's a fresh default; on update the existing stored
	// value is left untouched (see Save's CASE-guarded UPDATE).
	MaxConsecutiveFailures int
	// Activation is create-only: "" (TriggerActivationActive) creates the
	// schedule as Enabled says; TriggerActivationDraft forces it disabled
	// regardless of Enabled and stamps pipeline_schedules.activation so
	// ActivateSchedule can find it later (B8, #2359). Rejected on update —
	// activation is a one-time create-time decision, not an editable field.
	Activation string
	// CreatorKind / CreatorUserID are who is saving the schedule now (see
	// Schedule.CreatorKind). Set by the API from the request's verified
	// credential only; every save overwrites them, so an agent saving a
	// schedule a person made takes its artifact access away.
	CreatorKind   string `json:"-"`
	CreatorUserID string `json:"-"`
	// KeepCreator (update only) leaves the stored creator untouched: an
	// enable, disable, rename or timing tweak does not change what the
	// schedule runs, so it neither vouches for nor un-vouches it.
	KeepCreator bool `json:"-"`
	// Agent is set when an agent writes the schedule. Such a write can end in
	// ScheduleKept.
	Agent *ScheduleAgent `json:"-"`
}

// ScheduleStore is the persistence + listing API for
// pipeline_schedules. Lives alongside the pipeline.Store rather
// than as a separate package because the scheduler needs both
// (look up schedule, look up the pinned pipeline version).
type ScheduleStore struct {
	db *sql.DB
}

// NewScheduleStore returns a store backed by the given DB handle.
// The handle must already be migrated to v80+.
func NewScheduleStore(db *sql.DB) *ScheduleStore {
	return &ScheduleStore{db: db}
}

// sqlExecQuerier narrows *sql.DB and *sql.Tx to the two methods a
// tx-composable store function needs. Letting create/read helpers take
// this instead of a concrete *sql.DB is what lets the atomic
// routine-authoring path (Store.save, B8, #2359) create a schedule inside
// the SAME transaction as the routine + version write — the alternative,
// a second connection, cannot see the uncommitted pipeline row and cannot
// share the rollback.
type sqlExecQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Save creates or updates a schedule. Cron parse is delegated to
// the caller (CLI / API handler) so a 400 fires before we hit the
// DB; we still re-parse here to compute next_run_at.
func (s *ScheduleStore) Save(ctx context.Context, in SaveScheduleInput) (*Schedule, error) {
	if in.ID == "" {
		return createSchedule(ctx, s.db, in)
	}
	return updateSchedule(ctx, s.db, in)
}

// createSchedule validates in and inserts a new schedule row through x —
// s.db for the ordinary create path, or a *sql.Tx for the atomic
// routine-authoring path (Store.save, B8) that must commit the routine,
// its version and this row together or not at all. Factored out so the
// two paths validate and insert identically and can never diverge.
func createSchedule(ctx context.Context, x sqlExecQuerier, in SaveScheduleInput) (*Schedule, error) {
	prepared, err := prepareScheduleWrite(in)
	if err != nil {
		return nil, err
	}
	if in.Agent != nil {
		if err := checkAgentAdds(ctx, x, in); err != nil {
			return nil, err
		}
	}
	// Unpinned schedules resolve the current head at dispatch. Only an
	// explicit requesting chat may freeze an independent schedule binding.
	// A pinned schedule retains the immutable version's binding.
	if in.ChatOriginID == "" && in.TargetPipelineVersion != nil {
		err = x.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_versions WHERE pipeline_id=? AND version=?`, in.TargetPipelineID, *in.TargetPipelineVersion).Scan(&in.ChatOriginID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("insert schedule origin: %w", err)
		}
		if err = pinMayBind(ctx, x, in, in.ChatOriginID); err != nil {
			return nil, err
		}
	}

	prepared.in.ChatOriginID = in.ChatOriginID
	if in.CreateKey == "" {
		return insertScheduleRow(ctx, x, generateScheduleID(), prepared)
	}
	// The primary key arbitrates concurrent creates, including across handlers.
	sum := sha256.Sum256([]byte(in.WorkspaceID + "\x00" + in.CreateKey))
	id := "psched_c" + hex.EncodeToString(sum[:16])
	saved, err := insertScheduleRow(ctx, x, id, prepared)
	if !isUniqueViolation(err) {
		return saved, err
	}
	existing, err := getScheduleByID(ctx, x, id)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrScheduleCreateConflict
	}
	if err != nil {
		return nil, err
	}
	if !prepared.matches(existing) {
		return nil, ErrScheduleCreateConflict
	}
	existing.CreateReplayed = true
	return existing, nil
}

// preparedSchedule is the validated, derived form of a SaveScheduleInput —
// the parts createSchedule and upsertTriggerSchedule both need computed
// identically (cron/timezone validation, next fire time, marshaled JSON
// columns, the resolved enabled/activation pair) before they diverge on
// whether to INSERT or UPDATE.
type preparedSchedule struct {
	in             SaveScheduleInput
	nextRun        time.Time
	inputsJSON     []byte
	wakeInputsJSON []byte
	maxFailures    int
	enabled        bool
}

// ErrInvalidTrigger marks a validation failure in a schedule write —
// as opposed to a storage/infra failure — so a caller several layers up
// (the atomic routine-authoring HTTP handlers, B8 #2359) can tell "the
// caller's cron/timezone/policy was bad" (422) apart from "the database
// failed to insert/update the row" (500) with errors.Is instead of
// pattern-matching err.Error(), which would misclassify a genuine outage
// wrapped in the same enclosing "pipeline: save trigger" context as a
// validation error. Every return in this function that rejects the INPUT
// wraps this; insertScheduleRow/upsertTriggerSchedule's storage errors
// deliberately do not.
var ErrInvalidTrigger = errors.New("pipeline_schedules: invalid input")

// prepareScheduleWrite validates in and computes everything a create or
// create-or-update needs. Factored out of createSchedule so the atomic
// routine-authoring path (upsertTriggerSchedule, B8 code-review fix —
// re-saving a routine with a trigger must update its one schedule, not
// insert a duplicate enabled row) validates identically rather than
// re-implementing this block a third time.
func prepareScheduleWrite(in SaveScheduleInput) (preparedSchedule, error) {
	if in.WorkspaceID == "" || in.TargetPipelineID == "" || in.CronExpr == "" {
		return preparedSchedule{}, fmt.Errorf("%w: workspace_id + target_pipeline_id + cron_expr required", ErrInvalidTrigger)
	}
	if in.Timezone == "" {
		in.Timezone = "UTC"
	}
	// NextOccurrences owns the parser setup (its own doc comment says it
	// exists specifically so callers don't re-implement this); Activate
	// uses the same helper for the same reason.
	occurrences, err := NextOccurrences(in.CronExpr, in.Timezone, 1, time.Now())
	if err != nil {
		return preparedSchedule{}, fmt.Errorf("%w: %w", ErrInvalidTrigger, err)
	}
	nextRun := occurrences[0]
	if in.CatchupPolicy == "" {
		in.CatchupPolicy = CatchupOnce
	}
	if !validCatchupPolicies[in.CatchupPolicy] {
		return preparedSchedule{}, fmt.Errorf("%w: invalid catchup_policy %q (must be %q, %q, or %q)",
			ErrInvalidTrigger, in.CatchupPolicy, CatchupSkip, CatchupOnce, CatchupAll)
	}
	if err := validateSpread(in.CronExpr, in.Timezone, in.SpreadSeconds); err != nil {
		return preparedSchedule{}, err
	}
	if in.Activation != "" && in.Activation != TriggerActivationDraft {
		return preparedSchedule{}, fmt.Errorf("%w: invalid activation %q (must be empty or %q)",
			ErrInvalidTrigger, in.Activation, TriggerActivationDraft)
	}
	inputsJSON, err := json.Marshal(in.Inputs)
	if err != nil {
		return preparedSchedule{}, fmt.Errorf("marshal inputs: %w", err)
	}
	if string(inputsJSON) == "null" {
		inputsJSON = []byte("{}")
	}
	wakeInputsJSON, err := json.Marshal(in.WakeInputs)
	if err != nil {
		return preparedSchedule{}, fmt.Errorf("marshal wake inputs: %w", err)
	}
	if string(wakeInputsJSON) == "null" {
		wakeInputsJSON = []byte("{}")
	}
	maxFailures := in.MaxConsecutiveFailures
	if maxFailures <= 0 {
		maxFailures = defaultMaxConsecutiveFailures
	}
	// A draft trigger must not fire before a MANAGER activates it —
	// enforced here, not just by the caller, so a future call site can't
	// forget the pairing and ship a draft that runs unattended.
	enabled := in.Enabled
	if in.Activation == TriggerActivationDraft {
		enabled = false
	}
	return preparedSchedule{
		in: in, nextRun: nextRun, inputsJSON: inputsJSON, wakeInputsJSON: wakeInputsJSON,
		maxFailures: maxFailures, enabled: enabled,
	}, nil
}

// scheduleSaver is the person who saves the schedule, "" for an agent.
func scheduleSaver(in SaveScheduleInput) string {
	if in.CreatorKind == ScheduleCreatorHuman {
		return in.CreatorUserID
	}
	return ""
}

// insertScheduleRow inserts a new row for a validated preparedSchedule and
// reads it back through the same executor (so a caller inside a tx sees
// its own uncommitted write).
func insertScheduleRow(ctx context.Context, x sqlExecQuerier, id string, p preparedSchedule) (*Schedule, error) {
	now := time.Now().UTC()
	creator, err := resolveScheduleCreator(ctx, x, p.in.WorkspaceID, p.in.CreatorKind, p.in.CreatorUserID)
	if err != nil {
		return nil, err
	}
	_, err = x.ExecContext(ctx, `
INSERT INTO pipeline_schedules (
    id, workspace_id, name, target_pipeline_id, target_pipeline_version,
    cron_expr, timezone, inputs_json, enabled, next_run_at,
    wake_pipeline_id, wake_inputs_json, wake_fail_closed,
    catchup_policy,
    max_consecutive_failures,
    activation,
    created_at, updated_at, chat_origin_id,
    spread_seconds, spread_offset_seconds,
    creator_kind, creator_user_id, creator_member_id, creator_set_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, p.in.WorkspaceID, p.in.Name, p.in.TargetPipelineID,
		nullInt(p.in.TargetPipelineVersion),
		p.in.CronExpr, p.in.Timezone, string(p.inputsJSON), boolToInt(p.enabled),
		tsformat.Format(p.nextRun),
		nullStr(p.in.WakePipelineID), string(p.wakeInputsJSON), boolToInt(p.in.WakeFailClosed),
		p.in.CatchupPolicy,
		p.maxFailures,
		nullStr(p.in.Activation),
		tsformat.Format(now), tsformat.Format(now), nullableStr(p.in.ChatOriginID),
		p.in.SpreadSeconds, ScheduleSpreadOffset(id, p.in.SpreadSeconds),
		creator.kind, creator.user, creator.member, creator.setAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert schedule: %w", err)
	}
	if err := saveCreatorSetup(ctx, x, id); err != nil {
		return nil, err
	}
	if err := triggerauthor.Save(ctx, x, triggerauthor.RoutineSchedule, id, p.in.WorkspaceID, scheduleSaver(p.in)); err != nil {
		return nil, err
	}
	return getScheduleByID(ctx, x, id)
}

// saveCreatorSetup records what the schedule runs, as written, for the person
// just stored as its creator. Until it is recorded the schedule
// reaches no artifact. For an agent it records what a person may change
// without taking the schedule over.
func saveCreatorSetup(ctx context.Context, x sqlExecQuerier, id string) error {
	var kind string
	err := x.QueryRowContext(ctx, `SELECT COALESCE(creator_kind,'') FROM pipeline_schedules WHERE id=?`, id).Scan(&kind)
	setup := ""
	if err == nil && kind == ScheduleCreatorHuman {
		setup, err = savableScheduleSetup(ctx, x, id)
	} else if err == nil && kind == ScheduleCreatorAgent {
		setup, err = agentScheduleSetup(ctx, x, id)
	}
	if err == nil {
		_, err = x.ExecContext(ctx, `UPDATE pipeline_schedules SET creator_setup_sha256=NULLIF(?,'') WHERE id=?`, setup, id)
	}
	if err != nil {
		return fmt.Errorf("schedule creator setup: %w", err)
	}
	return nil
}

// upsertTriggerSchedule is the atomic routine-authoring path's write
// (Store.createTriggerTx, B8, #2359 code-review fix): it owns AT MOST ONE
// schedule per (workspace, target pipeline). Re-saving a routine with a
// trigger — which the routine-author skill instructs agents to do on
// every save — must update that one row, not insert a second enabled
// schedule that fires the routine twice per cadence. Scoped to this path
// only: the general-purpose ScheduleStore.Save (POST /pipeline-schedules)
// still lets a caller attach more than one schedule to a routine on
// purpose, and is unaffected.
//
// The lookup + write happen through x (a *sql.Tx from the caller's atomic
// save), so the whole thing commits or rolls back with the routine.
func upsertTriggerSchedule(ctx context.Context, x sqlExecQuerier, in SaveScheduleInput) (*Schedule, error) {
	prepared, err := prepareScheduleWrite(in)
	if err != nil {
		return nil, err
	}
	strict := false
	if in.Agent != nil {
		if strict, err = in.Agent.strict(ctx, x); err != nil {
			return nil, err
		}
	}
	var existingID string
	var existingSpread int
	var existingCron, existingTZ, existingOrigin, existingActivation string
	var existingNext sql.NullString
	err = x.QueryRowContext(ctx,
		`SELECT id, spread_seconds, cron_expr, timezone, next_run_at, COALESCE(chat_origin_id,''), COALESCE(activation,'') FROM pipeline_schedules
		 WHERE workspace_id = ? AND target_pipeline_id = ? AND deleted_at IS NULL
		 ORDER BY created_at ASC LIMIT 1`,
		in.WorkspaceID, in.TargetPipelineID,
	).Scan(&existingID, &existingSpread, &existingCron, &existingTZ, &existingNext, &existingOrigin, &existingActivation)
	if in.Agent != nil && (err == nil || errors.Is(err, sql.ErrNoRows)) {
		if kept := checkNotDeleted(ctx, x, in.WorkspaceID, in.TargetPipelineID); kept != nil {
			return nil, kept
		}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if strict {
			prepared.enabled, prepared.in.Activation = false, TriggerActivationDraft
		}
		return insertScheduleRow(ctx, x, generateScheduleID(), prepared)
	case err != nil:
		return nil, fmt.Errorf("look up existing trigger schedule: %w", err)
	}
	if in.Agent != nil {
		if err := checkAgentChanges(ctx, x, in, existingID); err != nil {
			return nil, err
		}
		// A draft waits for a person, also when the agent saves it again.
		if existingActivation == TriggerActivationDraft {
			prepared.enabled, prepared.in.Activation = false, TriggerActivationDraft
		} else if strict {
			same, err := sameTrigger(ctx, x, existingID, prepared)
			if err != nil {
				return nil, err
			}
			if !same {
				return nil, &ScheduleKept{ScheduleKeptStrict}
			}
			return getScheduleByID(ctx, x, existingID)
		}
	}
	origin, err := scheduleOrigin(ctx, x, in, existingOrigin)
	if err != nil {
		return nil, fmt.Errorf("existing trigger schedule: origin: %w", err)
	}
	now := time.Now().UTC()
	creator, err := resolveScheduleCreator(ctx, x, in.WorkspaceID, in.CreatorKind, in.CreatorUserID)
	if err != nil {
		return nil, err
	}
	// The trigger path has no spread field: keep what the schedule API set,
	// unless the new cron interval no longer admits it.
	if validateSpread(prepared.in.CronExpr, prepared.in.Timezone, existingSpread) != nil {
		existingSpread = 0
	}
	// Keep a due-but-unfired occurrence (held by the spread offset or waiting
	// for the next tick) when the cadence is unchanged, as updateSchedule does;
	// otherwise a re-save inside [T, T+offset) would skip occurrence T.
	nextRunToStore := prepared.nextRun
	if existingCron == prepared.in.CronExpr && existingTZ == prepared.in.Timezone && existingNext.Valid {
		if prev, perr := time.Parse(time.RFC3339Nano, existingNext.String); perr == nil && !prev.After(now) { // tsformat:allow: read-only parse, not a SQL comparison
			nextRunToStore = prev
		}
	}
	if _, err := x.ExecContext(ctx, `
UPDATE pipeline_schedules
SET name = ?, cron_expr = ?, timezone = ?, inputs_json = ?, enabled = ?,
    spread_seconds = ?, spread_offset_seconds = ?,
    next_run_at = ?, catchup_policy = ?,
    max_consecutive_failures = COALESCE(?, max_consecutive_failures),
    activation = ?, updated_at = ?, chat_origin_id = ?,
    creator_kind = ?, creator_user_id = ?, creator_member_id = ?, creator_set_at = ?
WHERE id = ?`,
		prepared.in.Name, prepared.in.CronExpr, prepared.in.Timezone, string(prepared.inputsJSON),
		boolToInt(prepared.enabled), existingSpread, ScheduleSpreadOffset(existingID, existingSpread),
		tsformat.Format(nextRunToStore), prepared.in.CatchupPolicy,
		nullIntIfPositive(prepared.in.MaxConsecutiveFailures),
		nullStr(prepared.in.Activation), tsformat.Format(now), nullableStr(origin),
		creator.kind, creator.user, creator.member, creator.setAt,
		existingID,
	); err != nil {
		return nil, fmt.Errorf("update existing trigger schedule: %w", err)
	}
	if err := saveCreatorSetup(ctx, x, existingID); err != nil {
		return nil, err
	}
	if err := triggerauthor.Save(ctx, x, triggerauthor.RoutineSchedule, existingID, in.WorkspaceID, scheduleSaver(in)); err != nil {
		return nil, err
	}
	return getScheduleByID(ctx, x, existingID)
}

// triggerSchedule is the schedule a routine save would update, nil when there
// is none.
func triggerSchedule(ctx context.Context, x sqlExecQuerier, workspaceID, pipelineID string) (*Schedule, error) {
	var id string
	if err := x.QueryRowContext(ctx, `SELECT id FROM pipeline_schedules WHERE workspace_id = ? AND target_pipeline_id = ? AND deleted_at IS NULL ORDER BY created_at ASC LIMIT 1`,
		workspaceID, pipelineID).Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("read the kept schedule: %w", err)
	}
	return getScheduleByID(ctx, x, id)
}

// nullIntIfPositive mirrors the update() CASE: a non-positive
// MaxConsecutiveFailures means "the caller didn't ask to change it",
// leaving the stored threshold (and any live circuit-breaker count)
// untouched via COALESCE, rather than resetting it to the default on
// every re-save.
func nullIntIfPositive(n int) any {
	if n > 0 {
		return n
	}
	return nil
}

// update is the pre-existing edit path, unchanged in behaviour — split out
// of Save so the create path above could be shared with the atomic
// routine-authoring path without also inheriting update's read-modify-write
// shape (preserving a due next_run_at, the breaker reset CASEs, etc.),
// which has no meaning for a row that doesn't exist yet.
func updateSchedule(ctx context.Context, x sqlExecQuerier, in SaveScheduleInput) (*Schedule, error) {
	if in.WorkspaceID == "" || in.TargetPipelineID == "" || in.CronExpr == "" {
		return nil, errors.New("pipeline_schedules: workspace_id + target_pipeline_id + cron_expr required")
	}
	if in.Activation != "" {
		return nil, errors.New("pipeline_schedules: activation is create-only; use ActivateSchedule to turn a draft on")
	}
	// A draft trigger's disabled state is a MANAGER-approval gate, not an
	// ordinary "off" — the generic update path (and the `enable`/PATCH
	// surfaces it backs) must not be able to flip it live behind that gate.
	// Only Activate (which also resolves the approval item) may do that.
	existingRow, gerr := getScheduleByID(ctx, x, in.ID)
	if gerr != nil {
		return nil, fmt.Errorf("update schedule: load existing: %w", gerr)
	}
	if in.ChatOriginID, gerr = scheduleOrigin(ctx, x, in, existingRow.ChatOriginID); gerr != nil {
		return nil, fmt.Errorf("update schedule: origin: %w", gerr)
	}
	if in.ChatOriginID == "" && in.TargetPipelineVersion != nil &&
		(existingRow.TargetPipelineID != in.TargetPipelineID || existingRow.TargetPipelineVersion == nil || *existingRow.TargetPipelineVersion != *in.TargetPipelineVersion) {
		var version string
		if gerr = x.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_versions WHERE pipeline_id=? AND version=?`, in.TargetPipelineID, *in.TargetPipelineVersion).Scan(&version); gerr != nil && !errors.Is(gerr, sql.ErrNoRows) {
			return nil, fmt.Errorf("update schedule: version origin: %w", gerr)
		}
		if gerr = pinMayBind(ctx, x, in, version); gerr != nil {
			return nil, gerr
		}
	}
	creator, err := resolveScheduleCreator(ctx, x, in.WorkspaceID, in.CreatorKind, in.CreatorUserID)
	if err != nil {
		return nil, err
	}
	keepCreator := boolToInt(in.KeepCreator)
	if existingRow.Activation == TriggerActivationDraft && in.Enabled {
		return nil, fmt.Errorf(
			"pipeline_schedules: %q is awaiting activation — use ActivateSchedule (POST .../activate), not update, to enable it",
			in.ID)
	}
	if in.Timezone == "" {
		in.Timezone = "UTC"
	}
	occurrences, err := NextOccurrences(in.CronExpr, in.Timezone, 1, time.Now())
	if err != nil {
		return nil, err
	}
	nextRun := occurrences[0]
	if in.CatchupPolicy == "" {
		in.CatchupPolicy = CatchupOnce
	}
	if !validCatchupPolicies[in.CatchupPolicy] {
		return nil, fmt.Errorf("pipeline_schedules: invalid catchup_policy %q (must be %q, %q, or %q)",
			in.CatchupPolicy, CatchupSkip, CatchupOnce, CatchupAll)
	}
	// Revalidate the spread only when it, the cron or the timezone changes: the
	// scan window moves with the calendar (a DST gap can enter it), and an
	// unrelated edit such as enable must not start failing for that. The runtime
	// clamp still bounds the offset at fire time.
	if existingRow.SpreadSeconds != in.SpreadSeconds || existingRow.CronExpr != in.CronExpr || existingRow.Timezone != in.Timezone {
		if err := validateSpread(in.CronExpr, in.Timezone, in.SpreadSeconds); err != nil {
			return nil, err
		}
	}
	inputsJSON, err := json.Marshal(in.Inputs)
	if err != nil {
		return nil, fmt.Errorf("marshal inputs: %w", err)
	}
	if string(inputsJSON) == "null" {
		inputsJSON = []byte("{}")
	}
	wakeInputsJSON, err := json.Marshal(in.WakeInputs)
	if err != nil {
		return nil, fmt.Errorf("marshal wake inputs: %w", err)
	}
	if string(wakeInputsJSON) == "null" {
		wakeInputsJSON = []byte("{}")
	}
	now := time.Now().UTC()

	// Update. consecutive_failures / disabled_reason reset to a clean
	// slate exactly when this Save re-enables a previously-disabled
	// schedule (enabled false→true) — the CASE reads the PRE-update
	// `enabled` column value, so it correctly distinguishes "was already
	// enabled, stays enabled" (leave the breaker state alone) from
	// "was disabled, now enabled" (re-enable = clean slate). This is the
	// single code path both the dedicated `schedules enable` CLI command
	// and any generic `update --enabled` call go through.
	// max_consecutive_failures only changes when the caller explicitly
	// passed a positive override; otherwise the stored value survives an
	// unrelated field edit (cron tweak, rename, ...).
	newMaxFailures := any(nil)
	if in.MaxConsecutiveFailures > 0 {
		newMaxFailures = in.MaxConsecutiveFailures
	}

	// Preserve a DUE-but-unfired occurrence across an edit that doesn't
	// change WHEN the schedule fires (#1430, 3.5). Recomputing
	// next_run_at = Next(now) on every Save silently pushes a row whose
	// next_run_at has already passed (due, waiting for the next tick) into
	// the future — the pending run is swallowed by an unrelated edit
	// (rename, input tweak, re-enable). When the cron expr AND timezone are
	// unchanged and the stored next_run_at is already due, keep it so the
	// pending occurrence still fires. Any change to cron/timezone
	// legitimately recomputes (the old bar no longer means anything).
	nextRunToStore := nextRun
	if existingRow.CronExpr == in.CronExpr && existingRow.Timezone == in.Timezone &&
		existingRow.NextRunAt != nil && !existingRow.NextRunAt.After(time.Now()) {
		nextRunToStore = *existingRow.NextRunAt
	}
	_, err = x.ExecContext(ctx, `
UPDATE pipeline_schedules
SET name = ?, target_pipeline_id = ?, target_pipeline_version = ?,
    cron_expr = ?, timezone = ?, inputs_json = ?, enabled = ?,
    max_consecutive_failures = COALESCE(?, max_consecutive_failures),
    consecutive_failures = CASE WHEN ? = 1 AND enabled = 0 THEN 0 ELSE consecutive_failures END,
    disabled_reason = CASE WHEN ? = 1 AND enabled = 0 THEN NULL ELSE disabled_reason END,
    next_run_at = ?, wake_pipeline_id = ?, wake_inputs_json = ?,
    wake_fail_closed = ?, catchup_policy = ?, updated_at = ?, chat_origin_id = ?,
    spread_seconds = ?, spread_offset_seconds = ?,
    creator_kind = CASE WHEN ? = 1 THEN creator_kind ELSE ? END,
    creator_user_id = CASE WHEN ? = 1 THEN creator_user_id ELSE ? END,
    creator_member_id = CASE WHEN ? = 1 THEN creator_member_id ELSE ? END,
    creator_set_at = CASE WHEN ? = 1 THEN creator_set_at ELSE ? END
WHERE id = ? AND deleted_at IS NULL`,
		in.Name, in.TargetPipelineID, nullInt(in.TargetPipelineVersion),
		in.CronExpr, in.Timezone, string(inputsJSON), boolToInt(in.Enabled),
		newMaxFailures,
		boolToInt(in.Enabled), boolToInt(in.Enabled),
		tsformat.Format(nextRunToStore),
		nullStr(in.WakePipelineID), string(wakeInputsJSON), boolToInt(in.WakeFailClosed),
		in.CatchupPolicy,
		tsformat.Format(now), nullableStr(in.ChatOriginID),
		in.SpreadSeconds, ScheduleSpreadOffset(in.ID, in.SpreadSeconds),
		keepCreator, creator.kind, keepCreator, creator.user, keepCreator, creator.member, keepCreator, creator.setAt,
		in.ID,
	)
	if err != nil {
		return nil, fmt.Errorf("update schedule: %w", err)
	}
	if in.KeepCreator {
		err = markPersonsEdit(ctx, x, in.ID)
	} else if err = saveCreatorSetup(ctx, x, in.ID); err == nil {
		err = triggerauthor.Save(ctx, x, triggerauthor.RoutineSchedule, in.ID, in.WorkspaceID, scheduleSaver(in))
	}
	if err != nil {
		return nil, err
	}
	return getScheduleByID(ctx, x, in.ID)
}

// GetByID returns a schedule by id, or ErrNotFound.
func (s *ScheduleStore) GetByID(ctx context.Context, id string) (*Schedule, error) {
	return getScheduleByID(ctx, s.db, id)
}

// getScheduleByID is GetByID's body, factored out to run against either
// s.db or the *sql.Tx the atomic routine-authoring path (Store.save, B8)
// holds — a row inserted moments ago in an uncommitted transaction is
// invisible to any other connection, so the read-back after that insert
// must go through the SAME tx.
func getScheduleByID(ctx context.Context, x sqlExecQuerier, id string) (*Schedule, error) {
	rows, err := x.QueryContext(ctx, scheduleSelect+` WHERE id = ? AND deleted_at IS NULL`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return scanSchedule(rows)
}

// List returns workspace schedules ordered by next_run_at ascending
// so "what fires next" is visually obvious in the UI.
//
// Rows whose target routine is soft-deleted are excluded: the delete
// path cascades since #2573, but schedules orphaned before that fix
// would otherwise keep appearing (with an empty routine column) in the
// API, CLI and calendar.
func (s *ScheduleStore) List(ctx context.Context, workspaceID string) ([]*Schedule, error) {
	return s.ListPage(ctx, workspaceID, 0, 0)
}

// ListPage returns a stable page of workspace schedules. A zero limit keeps
// the legacy unbounded behavior for internal callers; HTTP callers should
// provide a bounded limit.
func (s *ScheduleStore) ListPage(ctx context.Context, workspaceID string, limit, offset int) ([]*Schedule, error) {
	query := scheduleSelect + ` WHERE workspace_id = ? AND deleted_at IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM pipelines p
		       WHERE p.id = pipeline_schedules.target_pipeline_id
		         AND p.deleted_at IS NOT NULL
		  )
		  ORDER BY next_run_at ASC, id ASC`
	args := []any{workspaceID}
	if limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, limit, max(offset, 0))
	} else if offset > 0 {
		query += ` LIMIT -1 OFFSET ?`
		args = append(args, offset)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	defer rows.Close()
	var out []*Schedule
	for rows.Next() {
		s, err := scanSchedule(rows)
		if err != nil {
			return nil, fmt.Errorf("list schedules: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate schedules: %w", err)
	}
	return out, nil
}

// SoftDelete marks a schedule deleted; the scheduler skips
// deleted_at IS NOT NULL rows.
func (s *ScheduleStore) SoftDelete(ctx context.Context, id string) error {
	now := tsformat.Format(time.Now())
	res, err := s.db.ExecContext(ctx,
		`UPDATE pipeline_schedules SET deleted_at = ?, updated_at = ?, enabled = 0 WHERE id = ? AND deleted_at IS NULL`,
		now, now, id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ErrScheduleNotDraft is returned by Activate when the schedule wasn't
// created via atomic authoring with activation="draft" — there is nothing
// for a MANAGER's sign-off to turn on.
var ErrScheduleNotDraft = errors.New("pipeline_schedules: not awaiting activation")

// Activate turns a draft trigger on: enabled=1, activation cleared, and
// next_run_at recomputed from "now" — a schedule can sit in review for
// days, and firing every occurrence missed while it waited would be a
// catch-up backlog nobody asked for. It is the ONLY writer of a draft
// schedule's enabled/activation columns (B8, #2359); the API handler pairs
// this with resolving the review item proposeTriggerActivationInbox raised.
func (s *ScheduleStore) Activate(ctx context.Context, id string) (*Schedule, error) {
	return activateSchedule(ctx, s.db, id)
}

func activateSchedule(ctx context.Context, x sqlExecQuerier, id string) (*Schedule, error) {
	existing, err := getScheduleByID(ctx, x, id)
	if err != nil {
		return nil, err
	}
	if existing.Activation != TriggerActivationDraft {
		return nil, ErrScheduleNotDraft
	}
	occurrences, err := NextOccurrences(existing.CronExpr, existing.Timezone, 1, time.Now())
	if err != nil {
		return nil, err
	}
	nextRun := occurrences[0]
	now := tsformat.Format(time.Now())
	// The predicate — not just the earlier read — is what makes this
	// atomic: two concurrent Activate calls both pass the GetByID check
	// above before either writes, so without `AND activation = 'draft'`
	// here (and the RowsAffected check below) both would report success.
	// Whichever commits first flips the row; the second's UPDATE matches
	// zero rows and correctly reports ErrScheduleNotDraft instead. Mirrors
	// SoftDelete's guarded predicate + RowsAffected check in this same file.
	res, err := x.ExecContext(ctx,
		`UPDATE pipeline_schedules SET enabled = 1, activation = NULL, next_run_at = ?, updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL AND activation = ?`,
		tsformat.Format(nextRun), now, id, TriggerActivationDraft,
	)
	if err != nil {
		return nil, fmt.Errorf("activate schedule: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrScheduleNotDraft
	}
	return getScheduleByID(ctx, x, id)
}

// listDueSchedules returns enabled schedules whose next_run_at has
// passed. Called by the scheduler tick.
//
// next_run_at is compared as a string, so both sides use the
// fixed-width tsformat (#990). Legacy rows written pre-fix with the
// variable-width nanosecond layout (cron-derived whole seconds render with NO fraction)
// compare greater than a fractional bound for their boundary second —
// a one-poll-tick firing delay that self-heals as soon as the bound
// crosses into the next second, and disappears once the row's next
// UpdateAfterRun/Save rewrites it fixed-width.
func (s *ScheduleStore) listDueSchedules(ctx context.Context) ([]*Schedule, error) {
	now := time.Now()
	// The spread offset is applied in Go, not SQL: a legacy row's stored offset
	// may exceed what its cron interval admits and is clamped per row
	// (EffectiveSpreadOffset). SQL only narrows to nominally due rows.
	rows, err := s.db.QueryContext(ctx, scheduleSelect+`
WHERE enabled = 1 AND deleted_at IS NULL AND next_run_at <= ?
ORDER BY next_run_at ASC`,
		tsformat.Format(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Schedule
	for rows.Next() && len(out) < 100 {
		s, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		if s.SpreadOffsetSeconds > 0 && s.NextRunAt != nil &&
			s.NextRunAt.Add(time.Duration(EffectiveSpreadOffset(s))*time.Second).After(now) {
			continue
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// recordRun persists the outcome of a fire — last_run_at, last_status,
// last_run_id — and computes next_run_at from the cron expr.
//
// missedCount (#1422 item 2) is the number of cron occurrences beyond
// this one that were dropped on this tick per the schedule's
// catchup_policy (0 on a normal on-time fire); it overwrites
// last_missed_count so a resolved backlog goes back to 0 on its next
// on-time tick.
//
// Circuit breaker bookkeeping (#1405) rides along here since it's the
// same terminal-status transition: a COMPLETED fire resets
// consecutive_failures to 0 (the routine is healthy again); a FAILED
// fire increments it. SKIPPED / WAITING / DEDUPED are non-terminal or
// healthy-but-not-a-success outcomes and leave the counter untouched.
func (s *ScheduleStore) recordRun(ctx context.Context, scheduleID, runID, status string, nextRun time.Time, missedCount int) error {
	return s.recordOutcome(ctx, scheduleID, runID, status, "", nextRun, missedCount)
}

func (s *ScheduleStore) recordSkippedRun(ctx context.Context, scheduleID, reason string, nextRun time.Time, missedCount int) error {
	return s.recordOutcome(ctx, scheduleID, "", "SKIPPED", reason, nextRun, missedCount)
}

func (s *ScheduleStore) recordOutcome(ctx context.Context, scheduleID, runID, status, skipReason string, nextRun time.Time, missedCount int) error {
	now := tsformat.Format(time.Now())
	var counterSQL string
	switch status {
	case "COMPLETED":
		counterSQL = `, consecutive_failures = 0`
	case "FAILED":
		counterSQL = `, consecutive_failures = consecutive_failures + 1`
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE pipeline_schedules
SET last_run_at = ?, last_status = ?, last_skip_reason = ?, last_run_id = ?, next_run_at = ?, last_missed_count = ?, updated_at = ?`+counterSQL+`
WHERE id = ?`,
		now, status, skipReason, nullStr(runID), tsformat.Format(nextRun), missedCount, now, scheduleID,
	)
	return err
}

// recordCatchupSkip records a skipped main occurrence with its own time and
// no run link. Retaining the previous execution's time or ID would pair the
// new SKIPPED outcome with unrelated historical work. Wake-only checks retain
// their separate main-run telemetry convention in recordWakeCheck.
func (s *ScheduleStore) recordCatchupSkip(ctx context.Context, scheduleID string, missedCount int, nextRun time.Time) error {
	return s.recordSkippedRun(ctx, scheduleID, ScheduleSkipCatchup, nextRun, missedCount)
}

// disableForCircuitBreaker disables a schedule and stamps
// disabled_reason so the CLI can distinguish an operator-initiated
// disable (disabled_reason stays NULL) from a circuit-breaker trip.
func (s *ScheduleStore) disableForCircuitBreaker(ctx context.Context, scheduleID string) error {
	now := tsformat.Format(time.Now())
	_, err := s.db.ExecContext(ctx, `
UPDATE pipeline_schedules
SET enabled = 0, disabled_reason = ?, updated_at = ?
WHERE id = ?`,
		scheduleDisabledReasonCircuitBreaker, now, scheduleID,
	)
	return err
}

// recordWakeCheck persists the outcome of one wake-gate evaluation.
// Counters + last_wake_* are wake-only telemetry — last_run_* stays
// strictly about main runs. advanceNext is true when no main run
// follows (SKIPPED, or a fail-closed HELD tick), so the wake record is
// what moves next_run_at forward; on WOKE/ERROR the subsequent recordRun
// advances it. wake_fire_count counts ticks that fired the main run, so
// HELD (held, no main run) does NOT increment it — only WOKE and the
// fail-OPEN ERROR do.
func (s *ScheduleStore) recordWakeCheck(ctx context.Context, scheduleID, status string, nextRun time.Time, advanceNext bool) error {
	now := tsformat.Format(time.Now())
	fired := 0
	if status == WakeStatusWoke || status == WakeStatusError {
		fired = 1
	}
	if advanceNext {
		_, err := s.db.ExecContext(ctx, `
UPDATE pipeline_schedules
SET wake_check_count = wake_check_count + 1,
    wake_fire_count = wake_fire_count + ?,
    last_wake_at = ?, last_wake_status = ?, next_run_at = ?, updated_at = ?
WHERE id = ?`,
			fired, now, status, tsformat.Format(nextRun), now, scheduleID,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE pipeline_schedules
SET wake_check_count = wake_check_count + 1,
    wake_fire_count = wake_fire_count + ?,
    last_wake_at = ?, last_wake_status = ?, updated_at = ?
WHERE id = ?`,
		fired, now, status, now, scheduleID,
	)
	return err
}

// PipelineScheduler ticks every 30s, fires due schedules through
// the supplied Executor, and updates next_run_at.
//
// Multi-replica safe: when a leader Gate is attached (SetLeaderGate),
// the tick fires only on the replica holding the scheduler lease, so
// two replicas can't double-fire. A nil gate means "always leader" —
// the unchanged single-instance behaviour (#1376).
type PipelineScheduler struct {
	store     *ScheduleStore
	pipelines *Store // pipeline lookup for the run
	executor  *Executor
	logger    *slog.Logger

	// leaderGate, when non-nil, gates each tick on holding the scheduler
	// lease. Nil = single-instance (always fire).
	leaderGate leader.Gate

	// emitter records journal events for scheduler-level occurrences that
	// aren't per-run (circuit breaker trips, missed-occurrence catch-up).
	// Nil-safe via ensureEmitter — defaults to a no-op so schedulers built
	// without SetEmitter (most existing tests) keep working unchanged.
	emitter Emitter

	// maxConcurrency bounds how many due schedules fire at once per tick
	// (#1406). Before this, tick() called fireOne serially — one slow
	// COMPLETED/FAILED routine stalled every other due schedule for the
	// rest of that 30s tick. Mirrors PendingRunDispatcher's worker-pool
	// pattern (pending_dispatcher.go). Zero (the NewPipelineScheduler
	// default) falls back to defaultScheduleDispatchConcurrency at the
	// first tick; tests may set it directly before calling tick/Start.
	maxConcurrency int
	// sem is the bounded worker pool, sized lazily (via poolOnce) on the
	// first tick so a maxConcurrency set directly after construction (as
	// tests do) still takes effect.
	sem      chan struct{}
	poolOnce sync.Once
	// checkRetries counts, by schedule, the ticks that could not check whether
	// its due occurrence may start. A restart begins again.
	checkRetries sync.Map
	// dispatchSaturatedCount counts ticks where at least one due
	// schedule had to wait for a free pool slot — the observability
	// breadcrumb #1406 asks for so an under-provisioned scheduler (more
	// due schedules per tick than maxConcurrency) is visible rather than
	// silently queueing.
	dispatchSaturatedCount atomic.Int64

	// nowFn is the clock fireOne reads. Declared as a field rather than
	// called as time.Now() at each use site because fireOne's decisions
	// are all RELATIVE to the cron grid: whether an occurrence falls in
	// (next_run_at, now] decides emitMissedOccurrences, and where the
	// same instant sits relative to a cron boundary decides the catchup
	// branch. Reading the ambient wall clock made those outcomes depend
	// on what time of day the test happened to run — #1740, where
	// TestPipelineScheduler_FireOne_NoMissedOccurrences_NoEvent went red
	// on CI for ~1 second in every 3600 and looked like -shuffle order
	// dependence. Reading it once per fireOne also makes the four reads
	// coherent: nextRun and the missed-occurrence window can no longer
	// straddle a boundary between two separate time.Now() calls.
	// Defaults to time.Now; tests override it directly (in-package).
	nowFn func() time.Time

	stopCh    chan struct{}
	stopped   chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

// now reads the scheduler's clock, defaulting to time.Now so a
// PipelineScheduler built as a bare struct literal still works.
func (s *PipelineScheduler) now() time.Time {
	if s.nowFn == nil {
		return time.Now()
	}
	return s.nowFn()
}

// defaultScheduleDispatchConcurrency bounds how many due schedules fire
// concurrently in one tick when the caller hasn't overridden
// maxConcurrency. Same band as PendingRunDispatcher's
// defaultDispatchConcurrency (#834) — high enough that co-due schedules
// start together, low enough not to stampede the executor/provider.
const defaultScheduleDispatchConcurrency = 12

// SetLeaderGate attaches a leader-election gate so this scheduler only fires
// while its replica holds the scheduler lease. Call before Start. Passing nil
// (the default) keeps single-instance behaviour.
func (s *PipelineScheduler) SetLeaderGate(g leader.Gate) { s.leaderGate = g }

// SetEmitter wires the journal emitter used for scheduler-level events
// (circuit breaker trips #1405, missed-occurrence catch-up #1409). Nil
// (the default) keeps events unrecorded rather than panicking.
func (s *PipelineScheduler) SetEmitter(e Emitter) { s.emitter = ensureEmitter(e) }

// NewPipelineScheduler wires a scheduler ready to start. Caller
// invokes Start to spawn the tick goroutine.
func NewPipelineScheduler(store *ScheduleStore, pipelines *Store, executor *Executor, logger *slog.Logger) *PipelineScheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &PipelineScheduler{
		store:     store,
		pipelines: pipelines,
		executor:  executor,
		logger:    logger,
		emitter:   nopEmitter{},
		nowFn:     time.Now,
		stopCh:    make(chan struct{}),
		stopped:   make(chan struct{}),
	}
}

// Start spawns the tick goroutine. Idempotent — safe to call twice.
func (s *PipelineScheduler) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		go s.run(ctx)
	})
}

// Stop signals the tick goroutine to exit and blocks until it does.
// Idempotent.
func (s *PipelineScheduler) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		<-s.stopped
	})
}

func (s *PipelineScheduler) run(ctx context.Context) {
	defer close(s.stopped)
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	// Fire one tick on startup so newly-due schedules don't wait 30s
	s.tick(ctx)
	for {
		select {
		case <-s.stopCh:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick(ctx)
		}
	}
}

// tick fires every due schedule for this poll. Schedules dispatch onto a
// bounded worker pool (mirrors PendingRunDispatcher, pending_dispatcher.go)
// instead of running serially (#1406) — one slow COMPLETED/FAILED routine
// used to stall every other due schedule for the rest of the 30s tick.
// tick blocks until every schedule dispatched THIS call has finished (a
// per-tick sync.WaitGroup, not the scheduler's lifetime), so callers that
// invoke tick() directly and immediately assert on the outcome (existing
// tests, force-fire paths) keep working unchanged — what changed is that
// due schedules within one tick now run CONCURRENTLY with each other
// rather than one-at-a-time.
func (s *PipelineScheduler) tick(ctx context.Context) {
	// Leader gate: on a multi-replica deploy only the lease holder fires, so
	// two replicas don't both dispatch the same due schedule. Nil gate (the
	// single-instance default) always passes.
	// quiesce.SchedulerGate also refuses while a backup's quiet window is
	// closing or held; each fire below registers as its own writer.
	if s.leaderGate != nil && !s.leaderGate.IsLeader() {
		return
	}
	due, err := s.store.listDueSchedules(ctx)
	if err != nil {
		s.logger.Warn("pipeline scheduler: list due", "error", err)
		return
	}
	if len(due) == 0 {
		return
	}
	s.poolOnce.Do(func() {
		max := s.maxConcurrency
		if max < 1 {
			max = defaultScheduleDispatchConcurrency
		}
		s.maxConcurrency = max
		s.sem = make(chan struct{}, max)
	})

	var wg sync.WaitGroup
	saturatedThisTick := false
	for _, sched := range due {
		select {
		case s.sem <- struct{}{}:
		default:
			// Pool saturated: every worker slot is already claimed by an
			// earlier due schedule in THIS tick. Record the breadcrumb once
			// per tick (not once per waiting schedule — that would just be
			// a duplicate signal) so an under-provisioned scheduler (more
			// co-due schedules than maxConcurrency) is observable instead
			// of silently queueing, then fall through to a blocking
			// acquire — the schedule still fires, just after a slot frees.
			if !saturatedThisTick {
				saturatedThisTick = true
				s.dispatchSaturatedCount.Add(1)
				s.logger.Warn("pipeline scheduler: dispatch pool saturated",
					"due_count", len(due), "max_concurrency", s.maxConcurrency)
			}
			select {
			case s.sem <- struct{}{}:
			case <-ctx.Done():
				wg.Wait()
				return
			}
		}
		wg.Add(1)
		go func(sc *Schedule) {
			defer wg.Done()
			defer func() { <-s.sem }()
			s.fireOne(ctx, sc)
		}(sched)
	}
	wg.Wait()
}

// ScheduledFireIdempotencyKey derives a deterministic idempotency key for one
// OCCURRENCE of a trigger, so a re-fire of the same occurrence — a duplicate
// tick within the interval, or a process restart before the trigger's next_run
// is advanced — dedupes at the LookupOrReserve chokepoint, while the next
// occurrence (a distinct bucket) gets a fresh key and fires normally.
// Grounds the cron/deferred paths in exactly-once semantics (idempotency keys,
// per Stripe/AWS). The executor SILENTLY IGNORES an empty key — which is exactly
// why these two trigger sites double-fired before this key was populated.
//
// Exported so all firing paths share one dedup discipline: the pipeline cron
// scheduler and deferred dispatcher here, plus the agent scheduler
// (internal/scheduler, #816) and recurring-issue dispatcher (#813), which fire
// outside the pipeline executor and must reserve against the shared
// pipeline_run_idempotency table directly.
func ScheduledFireIdempotencyKey(kind, id, bucket string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + id + "\x00" + bucket))
	return kind + "-" + hex.EncodeToString(sum[:16])
}

func (s *PipelineScheduler) fireOne(ctx context.Context, sched *Schedule) {
	// A fire is a writer in the backup's quiet window barrier: its schedule
	// bookkeeping never lands between a snapshot and a file copy. The routine
	// run itself steps outside the gate (fireSingleOccurrence) — the busy
	// probe counts it. A window that closed since the tick leaves the
	// occurrence due for the first tick after release.
	wr, ok := quiesce.Enter(ctx)
	if !ok {
		return
	}
	defer wr.Leave()
	ctx = wr.Context()
	// Compute the next run BEFORE invoking — if the run takes longer
	// than the cron interval (e.g. minutely cron + 90s pipeline),
	// the next_run_at is already in the past when we exit and the
	// next tick fires it again. That's the expected behaviour for
	// short-interval crons; long-interval crons (daily, hourly)
	// have plenty of headroom.
	loc, zoneErr := time.LoadLocation(sched.Timezone)
	if zoneErr != nil {
		// Keep firing, but say so: the times are now UTC, not the schedule's.
		s.logger.Warn("pipeline scheduler: unknown timezone, using UTC",
			"schedule", sched.ID, "timezone", sched.Timezone, "error", zoneErr)
		loc = time.UTC
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	cronSched, err := parser.Parse(sched.CronExpr)
	if err != nil {
		s.logger.Error("pipeline scheduler: parse cron", "error", err, "schedule", sched.ID)
		// Disable the schedule to prevent infinite tick loops on a bad expr
		_, _ = s.store.db.ExecContext(ctx, `UPDATE pipeline_schedules SET enabled = 0 WHERE id = ?`, sched.ID)
		return
	}
	// One clock read for the whole fire. Every decision below is relative
	// to this instant, so two reads either side of a cron boundary can no
	// longer disagree about whether an occurrence has passed (#1740).
	now := s.now()
	nextRun := cronSched.Next(now.In(loc))

	// Missed-occurrence visibility (#1409): if this row's due bar
	// (NextRunAt) lagged behind now by more than one cron interval —
	// downtime, a stuck process, a long leader-election gap — a live
	// process would have fired more than once in that window. We still
	// only fire ONCE here (no backfill), but the silent loss is worth a
	// single breadcrumb so an incident review can see it.
	if sched.NextRunAt != nil {
		localNow := now.In(loc)
		if missed := countMissedOccurrences(cronSched, sched.NextRunAt.In(loc), localNow); missed > 0 {
			s.emitMissedOccurrences(ctx, sched, missed, *sched.NextRunAt, localNow)
		}
	}

	// Wake gate — when the schedule carries a probe routine, run it
	// first and only fall through to the main routine when the probe
	// says wake. A SKIPPED tick advances next_run_at via the wake
	// record (no recordRun follows) and leaves last_run_* untouched,
	// so the run telemetry stays strictly about main runs.
	//
	// A gated schedule always fires the SINGLE due occurrence — the
	// catchup_policy expansion below (skip / all) only applies to a plain
	// schedule, because the probe is evaluated LIVE ("is now the moment to
	// wake"), never re-run against a backdated timestamp. Backlog beyond
	// the one occurrence is still counted and surfaced via
	// notifyMissedOccurrences so it isn't silently invisible.
	if sched.WakePipelineID != "" {
		dueAt := scheduleDueAt(sched, now).In(loc) // cron reads the zone of the time it is given
		missed := len(missedOccurrencesSince(cronSched, dueAt, now))
		wake := s.runWakeCheck(ctx, sched)
		if wake.unchecked != nil {
			// Not the probe's failure, so its fail-open policy does not apply:
			// nothing was asked. The occurrence waits as the main run's would.
			s.startUnchecked(ctx, sched, nil, dueAt, nextRun, missed, wake.unchecked)
			return
		}
		// An answer from an earlier tick has been counted already.
		if !wake.earlier || !wake.proceed {
			if err := s.store.recordWakeCheck(ctx, sched.ID, wake.status, nextRun, !wake.proceed); err != nil {
				s.logger.Warn("pipeline scheduler: record wake check", "error", err, "schedule", sched.ID)
			}
		}
		if !wake.proceed {
			return
		}
		s.notifyMissedOccurrences(ctx, sched, dueAt, missed, CatchupOnce)
		s.fireSingleOccurrence(ctx, sched, dueAt, nextRun, missed)
		return
	}

	// Plain (ungated) schedule — apply the schedule's catchup_policy
	// (#1422 item 2). dueAt is the occurrence that made this row due;
	// extra is every ADDITIONAL occurrence that also came due before now
	// (scheduler downtime, a long disable/re-enable gap, …).
	dueAt := scheduleDueAt(sched, now).In(loc) // cron reads the zone of the time it is given
	extra := missedOccurrencesSince(cronSched, dueAt, now)
	if len(extra) == 0 {
		// Common case: on time. Behaviour is identical regardless of
		// catchup_policy — there is no backlog to apply a policy to.
		s.fireSingleOccurrence(ctx, sched, dueAt, nextRun, 0)
		return
	}

	policy := sched.CatchupPolicy
	if policy == "" {
		policy = CatchupOnce
	}
	switch policy {
	case CatchupSkip:
		missed := len(extra) + 1 // dueAt itself plus every extra occurrence
		s.notifyMissedOccurrences(ctx, sched, dueAt, missed, policy)
		if err := s.store.recordCatchupSkip(ctx, sched.ID, missed, nextRun); err != nil {
			s.logger.Warn("pipeline scheduler: record catchup skip", "error", err, "schedule", sched.ID)
		}
	case CatchupAll:
		allDue := append([]time.Time{dueAt}, extra...)
		for i, occ := range allDue {
			// Somebody may have switched the schedule off, or removed it,
			// while the run before was at work. Unread means not sure: the
			// rest waits for the next tick.
			if i > 0 {
				if current, err := s.store.GetByID(ctx, sched.ID); err != nil || !current.Enabled {
					s.logger.Info("pipeline scheduler: catch-up ends, the schedule is off or could not be read", "schedule", sched.ID, "error", err)
					break
				}
			}
			cursor := cronSched.Next(occ.In(loc))
			if !s.fireSingleOccurrence(ctx, sched, occ, cursor, 0) {
				break
			}
		}
	default: // CatchupOnce — unchanged pre-#1422 behaviour: fire exactly
		// the original due occurrence; report the rest as missed.
		s.notifyMissedOccurrences(ctx, sched, dueAt, len(extra), policy)
		s.fireSingleOccurrence(ctx, sched, dueAt, nextRun, len(extra))
	}
}

// maxCatchupFireOccurrences bounds how many occurrences
// missedOccurrencesSince will ever return, so a schedule left down (or
// disabled) for a long stretch can't turn one tick into an unbounded
// catch-up loop — CatchupAll processes at most this many fires per tick;
// any remainder is picked up (and further capped) on the following tick.
const maxCatchupFireOccurrences = 20

// scheduleDueAt is the occurrence timestamp that made this row due.
// next_run_at is that timestamp; it stays fixed across a mid-run restart
// (recordRun advances it only after the run returns), which is also why
// it doubles as the idempotency bucket for the occurrence. Defensive
// fallback (should never be nil for a due row): a minute bucket so
// distinct minutes still fire and we never dedupe forever.
func scheduleDueAt(sched *Schedule, now time.Time) time.Time {
	if sched.NextRunAt != nil {
		return sched.NextRunAt.UTC()
	}
	return now.UTC().Truncate(time.Minute)
}

// missedOccurrencesSince returns the cron occurrences strictly after
// `from` and at-or-before `now`, oldest first, capped at
// maxCatchupFireOccurrences. Used to size the backlog beyond the single
// occurrence that made a schedule row due.
func missedOccurrencesSince(cronSched cron.Schedule, from, now time.Time) []time.Time {
	var occs []time.Time
	t := from
	for len(occs) < maxCatchupFireOccurrences {
		t = cronSched.Next(t)
		if t.After(now) {
			break
		}
		occs = append(occs, t)
	}
	return occs
}

// notifyMissedOccurrences raises a low-noise MANAGER inbox notice when a
// schedule tick drops (catchup=skip) or reports (catchup=once) backlog
// occurrences, so the gap is visible instead of silently invisible.
// catchup=all never drops anything (missed==0), so this is a no-op for
// that policy. Dedup key is schedule+occurrence so a duplicate tick for
// the same due timestamp doesn't spam a second notice.
func (s *PipelineScheduler) notifyMissedOccurrences(ctx context.Context, sched *Schedule, dueAt time.Time, missed int, policy string) {
	if missed <= 0 {
		return
	}
	verb := "fired once for"
	if policy == CatchupSkip {
		verb = "skipped"
	}
	// WriteThreaded, not Insert: each due timestamp got its own SourceID, so
	// a schedule missing its window on five different days used to raise
	// five siblings instead of updating one card — exactly the "recurring
	// condition" case §12 names. ThreadKey drops the per-occurrence suffix,
	// so five days' worth of misses merge into the one card the accept line
	// asks for; SourceID is kept as-is for the per-occurrence audit trail
	// (still visible in the merged payload's history via mergeJSONObjects).
	if err := inbox.WriteThreaded(ctx, s.store.db, s.logger, inbox.Item{
		WorkspaceID: sched.WorkspaceID,
		Kind:        inbox.KindScheduleMissed,
		SourceID:    sched.ID + ":" + dueAt.UTC().Format(time.RFC3339),
		TargetRole:  "MANAGER",
		Title:       fmt.Sprintf("Schedule missed %d occurrence(s): %s", missed, sched.Name),
		BodyMD: fmt.Sprintf("Schedule **%s** was overdue and %s %d occurrence(s) (catchup policy: `%s`).",
			sched.Name, verb, missed, policy),
		SenderType: "pipeline",
		SenderName: sched.Name,
		Priority:   "medium",
		Payload: map[string]interface{}{
			"schedule_id":    sched.ID,
			"missed_count":   missed,
			"catchup_policy": policy,
		},
		ThreadKey:      "schedule:" + sched.ID + ":missed",
		AttentionClass: inbox.AttentionRepair,
		Actions:        []inbox.Action{{ID: "acknowledge", Label: "Acknowledge", Effect: "Marks the miss reviewed", Irreversible: false}},
	}); err != nil {
		s.logger.Warn("pipeline scheduler: inbox alert on missed occurrences", "error", err, "schedule", sched.ID)
	}
}

// fireSingleOccurrence resolves the target pipeline, invokes the executor
// for ONE specific cron occurrence, and records the outcome. This is the
// pre-#1422 fireOne body, parameterized by occurrence (the idempotency
// bucket — previously always sched.NextRunAt) and missedCount (persisted
// as telemetry via recordRun/recordCatchupSkip). Called once for the
// common on-time case and the gated/once-policy backlog case, and once
// per occurrence in a CatchupAll loop.
func (s *PipelineScheduler) fireSingleOccurrence(ctx context.Context, sched *Schedule, occurrence, nextRun time.Time, missedCount int) bool {
	pipeline, err := s.pipelines.GetByID(ctx, sched.TargetPipelineID)
	var unread *StartCheckFailed
	if errors.As(NewStartCheckFailed(err), &unread) && unread.Temporary {
		return s.startUnchecked(ctx, sched, nil, occurrence, nextRun, missedCount, unread)
	}
	if err != nil {
		s.logger.Error("pipeline scheduler: load pipeline", "error", err, "schedule", sched.ID)
		_ = s.store.recordRun(ctx, sched.ID, "", "FAILED", nextRun, missedCount)
		// This FAILED path (deleted/broken target routine) must alert too —
		// it returns before the post-execution alert below, so without this
		// a broken cron target fails silently forever.
		s.alertFailedScheduledRun(ctx, sched, "", "", "", "the schedule's target routine could not be loaded (deleted or broken)")
		// A permanently-broken target (deleted routine) fails every tick.
		// recordRun just bumped the consecutive-failure count; consult the
		// breaker here too so this path auto-disables like a runtime
		// failure does — otherwise the schedule fires and fails forever.
		// The pipeline never loaded, so there's no slug to label it with;
		// maybeTripCircuitBreaker falls back to "target routine".
		s.maybeTripCircuitBreaker(ctx, sched, "")
		return true
	}
	var inputs map[string]any
	if sched.InputsJSON != "" {
		_ = json.Unmarshal([]byte(sched.InputsJSON), &inputs)
	}

	// Bucket = the occurrence identity, so a re-fire of the SAME occurrence
	// (duplicate tick / restart before next_run_at advanced, or a
	// CatchupAll loop re-run after a crash) dedupes at the idempotency
	// chokepoint, while each distinct occurrence in a backlog gets its own
	// key; capacity admission may skip newer occurrences behind a waiting one.
	occBucket := occurrence.UTC().Format(time.RFC3339)
	dueAt := occurrence.UTC()

	in := RunInput{
		PipelineID: pipeline.ID,
		// Honour the pin: a schedule with target_pipeline_version set
		// executes that immutable version, not head — that is the whole
		// point of pinning a production schedule (see Schedule doc). A
		// missing pinned version surfaces as ErrPinnedVersionNotFound
		// from the executor and lands in the FAILED + alert path below —
		// never a silent head fallback.
		PinnedVersion: sched.TargetPipelineVersion,
		WorkspaceID:   sched.WorkspaceID,
		Inputs:        inputs,
		Mode:          ModeRun,
		TriggeredVia:  TriggeredViaSchedule,
		ChatOriginID:  sched.ChatOriginID,
		TriggeredByID: sched.ID,
		// #5339: the host vouches that this run is this schedule's own fire,
		// so its steps may be judged by the schedule's creator. A queued
		// (capacity-blocked) occurrence dispatched later does not carry it.
		ArtifactScheduleID: sched.ID,
		cronOrigin:         sched.authors,
		// The occurrence itself, persisted on the run as due_at so the
		// punctuality of this fire (started_at - due_at) is a fact the
		// schema holds, not one that has to be inferred from the schedule
		// row's since-advanced next_run_at (§19.3, B16).
		DueAt: &dueAt,
		// Exactly-once on the cron path: dedupe a re-fire of the same
		// occurrence (duplicate tick / restart before next_run_at advanced).
		IdempotencyKey: ScheduledFireIdempotencyKey("sched", sched.ID, occBucket),
	}

	// A restart/repeated tick must resolve an already accepted occurrence
	// before trying direct execution, even if capacity has since freed.
	pendingID := "pnd_" + in.IdempotencyKey
	accepted, pendingErr := NewPendingRunStore(s.store.db).Get(ctx, sched.WorkspaceID, pendingID)
	if pendingErr != nil {
		s.logger.Warn("pipeline scheduler: inspect accepted occurrence", "schedule", sched.ID, "error", pendingErr)
		return false
	}
	if accepted != nil {
		if err := s.queueScheduledOccurrence(ctx, sched, pipeline, in, nextRun, missedCount); err != nil {
			s.logger.Warn("pipeline scheduler: record accepted occurrence", "schedule", sched.ID, "error", err)
			return false
		}
		return true
	}

	// The run is running work, not a write the barrier can wait for. It is
	// admitted while the fire's writer is still inside the gate — so it is
	// counted as busy before the writer steps out, and a window that closes
	// in between cannot hold over it — then the fire steps out for the run
	// and back in (after any window) for the bookkeeping below.
	adm, ok := quiesce.StartRun(ctx)
	if !ok {
		// A window closed before this fire entered (the fire's writer is
		// not inside): leave the occurrence due for the first tick after
		// release.
		return false
	}
	var res *RunResult
	var runErr error
	err = quiesce.Outside(ctx, func() {
		defer adm.Done()
		res, runErr = s.executor.Run(adm.Context(), in)
	})
	if err != nil {
		return false
	}

	// concurrency_policy "skip" (ODCH-RT-25): the previous run still holds the
	// slot, so this occurrence is dropped on purpose. SKIPPED, like a
	// non-active routine: no failure, no alert, no circuit-breaker tick.
	if SkipsStartWhenBusy(pipeline.DefinitionJSON, runErr) {
		s.logger.Info("pipeline scheduler: skipping start, the previous run is still going",
			"schedule", sched.ID, "pipeline", pipeline.Slug)
		if err := s.store.recordSkippedRun(ctx, sched.ID, ScheduleSkipBusy, nextRun, missedCount); err != nil {
			s.logger.Warn("pipeline scheduler: record skipped run", "error", err)
		}
		return true
	}

	if errors.Is(runErr, ErrConcurrencyLimitReached) && (res == nil || res.RunID == "") {
		if err := s.queueScheduledOccurrence(ctx, sched, pipeline, in, nextRun, missedCount); err != nil {
			s.logger.Warn("pipeline scheduler: queue capacity-blocked occurrence", "schedule", sched.ID, "error", err)
			return false
		}
		return true
	}

	// The routine moved to another crew while this run was starting. Nothing
	// ran; the next tick starts it as it is then.
	if errors.Is(runErr, ErrRoutineChanged) && (res == nil || res.RunID == "") {
		return false
	}

	// Nobody could tell whether the routine may start. A busy database is asked
	// again at the next few ticks; anything else, or a longer trouble, is said
	// aloud. Neither is the routine's failure.
	var unchecked *StartCheckFailed
	if errors.As(runErr, &unchecked) && (res == nil || res.RunID == "") {
		return s.startUnchecked(ctx, sched, pipeline, occurrence, nextRun, missedCount, unchecked)
	}
	s.checked(sched.ID)

	// Governance airbag: a routine that is 'proposed' (unapproved) or
	// 'disabled' (admin-killed) is refused by the executor. On the cron path
	// that is a SKIP, not a failure — advance next_run_at and stay quiet
	// rather than firing a MANAGER alert on every tick (which would spam the
	// inbox for the whole time a routine sits disabled or awaiting approval).
	if errors.Is(runErr, ErrRoutineNotActive) {
		s.logger.Info("pipeline scheduler: skipping non-active routine",
			"schedule", sched.ID, "pipeline", pipeline.Slug, "reason", runErr)
		if err := s.store.recordSkippedRun(ctx, sched.ID, ScheduleSkipInactive, nextRun, missedCount); err != nil {
			s.logger.Warn("pipeline scheduler: record skipped run", "error", err)
		}
		return true
	}

	// So is a version nobody approved: the schedule stays on and starts again
	// once somebody approves it. Unlike a disabled routine nobody decided this,
	// so the schedule's one inbox card says who can.
	var refused *VersionRefused
	if errors.As(runErr, &refused) && (res == nil || res.RunID == "") {
		if err := s.store.recordRun(ctx, sched.ID, "", ScheduleNeedsApproval, nextRun, missedCount); err != nil {
			s.logger.Warn("pipeline scheduler: record run", "error", err)
			return false
		}
		s.alertRefused(ctx, sched, pipeline, "", refused)
		return true
	}

	status := "FAILED"
	runID := ""
	if res != nil {
		runID = res.RunID
		if runErr == nil {
			switch res.Status {
			case "COMPLETED":
				status = "COMPLETED"
			case "WAITING":
				// The run parked on a human approval (wait step) — a
				// healthy, NON-terminal outcome, not a failure. Record it
				// as WAITING so the schedules list shows the truth, and
				// skip the failed-run alert below (the waitpoint itself
				// already raised its own approval inbox card).
				status = "WAITING"
			case "RUNNING":
				// The server went away during the run; the next one goes on
				// with it.
				status = "RUNNING"
			case "DEDUPED":
				// A re-fire of the same occurrence (duplicate tick / restart
				// before next_run_at advanced) hit the idempotency chokepoint —
				// the original run owns the result. That's a SUCCESSFUL dedup,
				// not a failure: record it as DEDUPED and skip the MANAGER alert
				// below (without this it falls through to FAILED and raises a
				// false alarm for a healthy idempotency hit).
				status = "DEDUPED"
			}
		}
	}
	// A routine it calls waits for an approval. The run did fail, but as above
	// that is no reason to switch the schedule off.
	unapprovedCall := runErr == nil && status == "FAILED" && res != nil && res.refusedCall != nil
	if unapprovedCall {
		status = ScheduleNeedsApproval
	}
	if runErr != nil {
		s.logger.Warn("pipeline scheduler: run failed", "schedule", sched.ID, "pipeline", pipeline.Slug, "error", runErr)
	}

	recorded := true
	if err := s.store.recordRun(ctx, sched.ID, runID, status, nextRun, missedCount); err != nil {
		recorded = false
		s.logger.Warn("pipeline scheduler: record run", "error", err)
	}

	if unapprovedCall {
		s.alertRefused(ctx, sched, pipeline, runID, res.refusedCall)
	}
	if status == "FAILED" {
		errLine := "the run did not complete"
		if runErr != nil {
			errLine = truncateForPreview(runErr.Error())
		}
		s.alertFailedScheduledRun(ctx, sched, pipeline.ID, pipeline.Slug, runID, errLine)
		s.maybeTripCircuitBreaker(ctx, sched, pipeline.Slug)
	}
	return recorded
}

// startUnchecked settles an occurrence for which nobody could tell whether its
// routine may start, and says whether it is done with. pipeline is nil when the
// routine itself was not read.
func (s *PipelineScheduler) startUnchecked(ctx context.Context, sched *Schedule, pipeline *Pipeline, occurrence, nextRun time.Time, missedCount int, unchecked *StartCheckFailed) bool {
	if unchecked.Temporary && s.retryCheck(sched.ID, occurrence) {
		return false
	}
	s.checked(sched.ID)
	id, slug := sched.TargetPipelineID, ""
	if pipeline != nil {
		slug = pipeline.Slug
	}
	s.logger.Error("pipeline scheduler: start could not be checked", "schedule", sched.ID, "pipeline", slug, "error", unchecked)
	if err := s.store.recordRun(ctx, sched.ID, "", ScheduleCheckFailed, nextRun, missedCount); err != nil {
		s.logger.Warn("pipeline scheduler: record run", "error", err)
		return false
	}
	s.alertFailedScheduledRun(ctx, sched, id, slug, "", "Crewship could not check whether the routine may start, so it did not start. The server log has the reason")
	return true
}

// checkTries is how many ticks could not check one occurrence.
type checkTries struct {
	occurrence time.Time
	n          int
}

// retryCheck counts one more try of the occurrence and says whether another one
// is allowed. One schedule is fired by one worker at a time.
func (s *PipelineScheduler) retryCheck(id string, occurrence time.Time) bool {
	v, _ := s.checkRetries.Load(id)
	tries, _ := v.(checkTries)
	if !tries.occurrence.Equal(occurrence) {
		tries = checkTries{occurrence: occurrence}
	}
	tries.n++
	s.checkRetries.Store(id, tries)
	return tries.n <= scheduleCheckRetries
}

func (s *PipelineScheduler) checked(id string) { s.checkRetries.Delete(id) }

// maybeTripCircuitBreaker checks whether this FAILED fire pushed the
// schedule's consecutive-failure streak to (or past) its trip
// threshold and, if so, disables it (#1405). sched is the row as it
// was BEFORE this fire's recordRun — its ConsecutiveFailures is the
// pre-fire count, so + 1 is exactly the count recordRun just
// persisted. Guarded on sched.DisabledReason so a caller that fires an
// already-tripped schedule directly (bypassing listDueSchedules'
// enabled=1 filter) can never re-trip or double-alert.
// maxMissedOccurrenceScan bounds countMissedOccurrences' walk so a
// pathological case (a sub-minute cron left dark for months) can't spin
// the loop indefinitely. Past this many occurrences we stop counting
// and report the cap — the exact figure doesn't matter once it's this
// large; "the schedule was down for a very long time" is the message.
const maxMissedOccurrenceScan = 10000

// countMissedOccurrences walks cronSched forward from `from` (a
// schedule's stale next_run_at) counting occurrences that fall at or
// before `now` — i.e. fires that a continuously-running process would
// have made but this one didn't. Capped at maxMissedOccurrenceScan.
func countMissedOccurrences(cronSched cron.Schedule, from, now time.Time) int {
	missed := 0
	cursor := from
	for missed < maxMissedOccurrenceScan {
		next := cronSched.Next(cursor)
		if next.After(now) {
			break
		}
		missed++
		cursor = next
	}
	return missed
}

// emitMissedOccurrences records the #1409 observability breadcrumb: a
// schedule recovering from a gap wide enough to have silently absorbed
// one or more cron occurrences.
func (s *PipelineScheduler) emitMissedOccurrences(ctx context.Context, sched *Schedule, missed int, windowStart, windowEnd time.Time) {
	s.logger.Warn("pipeline scheduler: schedule recovering from downtime — occurrences skipped",
		"schedule", sched.ID, "missed", missed, "window_start", windowStart, "window_end", windowEnd)
	_, _ = s.emitter.Emit(ctx, journal.Entry{
		WorkspaceID: sched.WorkspaceID,
		Type:        journal.EntryPipelineScheduleMissedOccurrences,
		Severity:    journal.SeverityWarn,
		ActorType:   journal.ActorOrchestrator,
		ActorID:     sched.ID,
		Summary: fmt.Sprintf("Schedule %s skipped %d occurrence(s) between %s and %s",
			sched.Name, missed, windowStart.UTC().Format(time.RFC3339), windowEnd.UTC().Format(time.RFC3339)),
		Payload: map[string]any{
			"schedule_id":  sched.ID,
			"missed_count": missed,
			"window_start": windowStart.UTC().Format(time.RFC3339),
			"window_end":   windowEnd.UTC().Format(time.RFC3339),
		},
	})
}

func (s *PipelineScheduler) maybeTripCircuitBreaker(ctx context.Context, sched *Schedule, pipelineSlug string) {
	if sched.DisabledReason == scheduleDisabledReasonCircuitBreaker {
		return
	}
	maxFailures := sched.MaxConsecutiveFailures
	if maxFailures <= 0 {
		maxFailures = defaultMaxConsecutiveFailures
	}
	newCount := sched.ConsecutiveFailures + 1
	if newCount < maxFailures {
		return
	}
	if err := s.store.disableForCircuitBreaker(ctx, sched.ID); err != nil {
		s.logger.Warn("pipeline scheduler: circuit breaker disable", "error", err, "schedule", sched.ID)
		return
	}
	label := pipelineSlug
	if label == "" {
		label = "target routine"
	}
	s.logger.Warn("pipeline scheduler: circuit breaker tripped — schedule disabled",
		"schedule", sched.ID, "pipeline", label, "consecutive_failures", newCount, "max", maxFailures)
	_, _ = s.emitter.Emit(ctx, journal.Entry{
		WorkspaceID: sched.WorkspaceID,
		Type:        journal.EntryPipelineScheduleCircuitBreaker,
		Severity:    journal.SeverityError,
		ActorType:   journal.ActorOrchestrator,
		ActorID:     sched.ID,
		Summary:     fmt.Sprintf("Schedule %s disabled after %d straight failures", sched.Name, newCount),
		Payload: map[string]any{
			"schedule_id":              sched.ID,
			"pipeline_slug":            label,
			"consecutive_failures":     newCount,
			"max_consecutive_failures": maxFailures,
		},
	})
	// WriteThreaded, not Insert: Insert's INSERT OR IGNORE meant a schedule
	// re-enabled and then tripping the breaker AGAIN silently dropped the
	// second alert (the (kind, source_id) row from the first trip already
	// existed). WriteThreaded resurrects the same thread instead — the
	// "one card across repeats of the same recurring condition" contract.
	if err := inbox.WriteThreaded(ctx, s.store.db, s.logger, inbox.Item{
		WorkspaceID: sched.WorkspaceID,
		Kind:        inbox.KindScheduleCircuitBreakerTripped,
		SourceID:    sched.ID,
		TargetRole:  "MANAGER",
		Title:       fmt.Sprintf("Routine %s paused after %d straight failures", label, newCount),
		BodyMD: fmt.Sprintf(
			"Schedule **%s** (routine `%s`) failed %d times in a row and has been auto-disabled to stop the spam / cost bleed. "+
				"Inspect the recent failed runs, fix the cause, then `crewship routine schedules enable %s`.",
			sched.Name, label, newCount, sched.ID),
		SenderType: "pipeline",
		SenderName: sched.Name,
		Priority:   "high",
		Payload: map[string]interface{}{
			"schedule_id":          sched.ID,
			"consecutive_failures": newCount,
		},
		ThreadKey:      "schedule:" + sched.ID + ":circuit_breaker",
		AttentionClass: inbox.AttentionRepair,
		Actions:        []inbox.Action{{ID: "acknowledge", Label: "Acknowledge", Effect: "Marks the outage reviewed", Irreversible: false}},
	}); err != nil {
		s.logger.Warn("pipeline scheduler: circuit breaker inbox alert", "error", err, "schedule", sched.ID)
	}
}

// alertFailedScheduledRun surfaces a failed cron run as a MANAGER inbox item
// so a broken cron doesn't fail silently — nobody is watching a scheduled run
// live. Invoked for EVERY recordRun(..., "FAILED", ...) path, including the
// early target-load failure where pipelineID/pipelineSlug are unknown.
//
// Dedup key (SourceID) is the run id, falling back to the schedule id when the
// run never started, so INSERT OR IGNORE yields one item per failed run rather
// than a flood. Ad-hoc runs never call this — the operator who triggered them
// is already looking at the result.
func (s *PipelineScheduler) alertFailedScheduledRun(ctx context.Context, sched *Schedule, pipelineID, pipelineSlug, runID, errLine string) {
	sourceID := runID
	if sourceID == "" {
		sourceID = sched.ID
	}
	label := pipelineSlug
	if label == "" {
		label = "target routine"
	}
	if err := inbox.Insert(ctx, s.store.db, s.logger, inbox.Item{
		WorkspaceID: sched.WorkspaceID,
		Kind:        inbox.KindFailedRun,
		SourceID:    sourceID,
		TargetRole:  "MANAGER",
		Title:       fmt.Sprintf("Scheduled routine failed: %s", label),
		BodyMD:      fmt.Sprintf("Schedule **%s** fired `%s` and it failed — %s.", sched.Name, label, errLine),
		SenderType:  "pipeline",
		SenderName:  sched.Name,
		Priority:    "high",
		Payload: map[string]interface{}{
			"schedule_id": sched.ID,
			"pipeline_id": pipelineID,
			"run_id":      runID,
		},
	}); err != nil {
		s.logger.Warn("pipeline scheduler: inbox alert on failed run", "error", err, "schedule", sched.ID)
	}
}

// evalWakeProbe maps a wake-probe invocation's outcome to
// (proceed, wakeStatus). This is the single security-critical wake-gate
// decision (#1372): the ONLY affirmative outcome is a COMPLETED run whose
// final output is truthy. Every other shape — an executor error, a nil
// result, a timeout (surfaced as an error), or any non-COMPLETED status —
// is "non-affirmative" and its handling is governed by failClosed:
//
//   - COMPLETED + truthy output → (true,  WOKE)     — probe said wake
//   - COMPLETED + falsey output → (false, SKIPPED)  — probe said skip
//   - non-affirmative, fail-OPEN  (default) → (true,  ERROR) — fire anyway
//   - non-affirmative, fail-CLOSED          → (false, HELD)  — hold the run
//
// Fail-OPEN stays the default so a plain monitoring schedule whose probe
// flaps does not go silently blind; the ERROR status keeps the breakage
// visible. Fail-CLOSED is the safe default for an UNATTENDED gate: a
// broken or tampered probe must not be the thing that green-lights an
// autonomous run, so any outcome that cannot AFFIRM "wake" holds instead.
//
// Truthiness reuses evalIfCondition, the same falsey rule step `if:`
// conditions use (empty/false/0/null/nil/no/off → skip), so probe
// authors learn one rule for both features. Note an empty/ambiguous
// output on a COMPLETED run is already non-affirmative → SKIPPED, so it
// never fires the main run regardless of policy.
func evalWakeProbe(res *RunResult, runErr error, failClosed bool) (bool, string) {
	// A DEDUPED probe means a duplicate tick (or a restart before next_run_at
	// advanced) hit the probe's own idempotency key — the ORIGINAL tick's
	// probe already owns the wake decision for this occurrence (#1430, 3.6).
	// Treating DEDUPED as a generic non-affirmative outcome would fail OPEN and
	// fire the main routine off the dedupe, even when the in-flight probe would
	// return falsey. It is neither a truthy probe nor a failure: do NOT fire,
	// and don't touch the fail-open/closed policy (there is nothing broken to
	// protect against — a probe IS deciding). Record it as a skipped tick.
	// The same goes for a probe that has not finished, for example because it
	// waits for a person: its later answer is not for this occurrence.
	if runErr == nil && res != nil {
		switch res.Status {
		case "DEDUPED", "WAITING", "QUEUED", "RUNNING":
			return false, WakeStatusSkipped
		}
	}
	if runErr != nil || res == nil || res.Status != "COMPLETED" {
		if failClosed {
			return false, WakeStatusHeld
		}
		return true, WakeStatusError
	}
	if evalIfCondition(res.Output) {
		return true, WakeStatusWoke
	}
	return false, WakeStatusSkipped
}

// runWakeCheck executes the schedule's probe routine and delegates the
// outcome mapping to evalWakeProbe (which owns the fail-open/fail-closed
// policy). A non-affirmative probe is logged so a broken gate stays
// visible whether it failed open (fired anyway) or closed (held).
//
// A tick that comes back to an occurrence finds the probe already run. The
// probe is not repeated: its stored run is judged as it was the first time, so
// a main run that could not start then can start now. The main run's own key
// keeps it to one. A probe that has no result yet still decides nothing, and
// neither does one that answered for another set-up of the schedule.
func (s *PipelineScheduler) runWakeCheck(ctx context.Context, sched *Schedule) wakeAnswer {
	var wakeInputs map[string]any
	if sched.WakeInputsJSON != "" {
		_ = json.Unmarshal([]byte(sched.WakeInputsJSON), &wakeInputs)
	}
	// The wake probe is an arbitrary user routine that CAN have side effects, so
	// a re-fire of the same occurrence must dedupe too (not just the main run).
	// Key it on the occurrence with a "wake" discriminator so it never collides
	// with the main run's key for the same tick.
	wakeBucket := time.Now().UTC().Truncate(time.Minute).Format(time.RFC3339)
	if sched.NextRunAt != nil {
		wakeBucket = sched.NextRunAt.UTC().Format(time.RFC3339)
	}
	setup, err := json.Marshal(map[string]string{wakeSetupKey: wakeSetup(sched)})
	if err != nil {
		return wakeAnswer{unchecked: &StartCheckFailed{err: err}}
	}
	res, err := s.executor.Run(ctx, RunInput{
		MetadataJSON:   string(setup),
		PipelineID:     sched.WakePipelineID,
		WorkspaceID:    sched.WorkspaceID,
		Inputs:         wakeInputs,
		Mode:           ModeRun,
		TriggeredVia:   TriggeredViaWakeCheck,
		TriggeredByID:  sched.ID,
		IdempotencyKey: ScheduledFireIdempotencyKey("sched-wake", sched.ID, wakeBucket),
	})
	var answer wakeAnswer
	if errors.As(err, &answer.unchecked) && (res == nil || res.RunID == "") {
		return answer
	}
	answer.unchecked = nil
	if err == nil && res != nil && res.Status == "DEDUPED" {
		stored, readErr := s.earlierProbe(ctx, sched, res.RunID)
		if readErr != nil {
			if !errors.As(NewStartCheckFailed(readErr), &answer.unchecked) {
				answer.unchecked = &StartCheckFailed{Temporary: true, err: readErr} // Shutdown: ask again.
			}
			return answer
		}
		if stored != nil {
			res, answer.earlier = stored, true
		} else {
			s.logger.Warn("pipeline scheduler: the earlier wake check has no answer for the schedule as it is now, main run not started",
				"schedule", sched.ID, "wake_pipeline", sched.WakePipelineID, "run", res.RunID)
		}
	}
	proceed, status := evalWakeProbe(res, err, sched.WakeFailClosed)
	answer.proceed, answer.status = proceed, status
	if status == WakeStatusError || status == WakeStatusHeld {
		// Scrub before logging: a wake-probe error can echo rendered step
		// content, which may include a templated secret ({{ secrets.* }}).
		errMsg := ""
		if err != nil {
			errMsg = scriptAuditScrubber.Scrub(err.Error())
		} else if res != nil {
			errMsg = scriptAuditScrubber.Scrub(res.ErrorMessage)
		}
		disposition := "failing open — firing main run"
		if status == WakeStatusHeld {
			disposition = "failing closed — holding run"
		}
		s.logger.Warn("pipeline scheduler: wake check failed — "+disposition,
			"schedule", sched.ID, "wake_pipeline", sched.WakePipelineID,
			"fail_closed", sched.WakeFailClosed, "error", errMsg)
	}
	return answer
}

// wakeAnswer is what the wake gate says about one occurrence. unchecked means
// that the probe could not even be started or its result not read. earlier
// means that the answer comes from a run of an earlier tick.
type wakeAnswer struct {
	proceed, earlier bool
	status           string
	unchecked        *StartCheckFailed
}

// wakeSetupKey is where a probe's run keeps the wakeSetup it answered for.
const wakeSetupKey = "wake_setup"

// wakeSetup names what the schedule asks its probe and what it starts then.
func wakeSetup(sched *Schedule) string {
	version := ""
	if sched.TargetPipelineVersion != nil {
		version = strconv.Itoa(*sched.TargetPipelineVersion)
	}
	line := fmt.Sprintf("%q", []string{sched.WakePipelineID, sched.WakeInputsJSON, strconv.FormatBool(sched.WakeFailClosed), sched.TargetPipelineID, version, sched.InputsJSON})
	return fmt.Sprintf("%x", sha256.Sum256([]byte(line)))
}

// earlierProbe is the finished probe run under runID, nil when there is none
// for this schedule as it is now and the probe's present version.
func (s *PipelineScheduler) earlierProbe(ctx context.Context, sched *Schedule, runID string) (*RunResult, error) {
	if s.executor.runStore == nil || runID == "" {
		return nil, nil
	}
	rec, err := s.executor.runStore.Get(ctx, runID)
	if errors.Is(err, ErrRunNotFoundInStore) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the earlier wake check: %w", err)
	}
	if rec.WorkspaceID != sched.WorkspaceID || rec.PipelineID != sched.WakePipelineID || rec.TriggeredByID != sched.ID {
		return nil, nil
	}
	var meta map[string]any
	if json.Unmarshal([]byte(rec.MetadataJSON), &meta) != nil || meta[wakeSetupKey] != wakeSetup(sched) {
		return nil, nil
	}
	probe, err := s.pipelines.GetByID(ctx, rec.PipelineID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the wake routine: %w", err)
	}
	if rec.DefinitionHash == "" || rec.DefinitionHash != probe.DefinitionHash {
		return nil, nil
	}
	switch rec.Status {
	case RunStatusCompleted, RunStatusFailed, RunStatusCancelled:
		return &RunResult{RunID: rec.ID, PipelineID: rec.PipelineID, Status: strings.ToUpper(string(rec.Status)), Output: rec.Output, ErrorMessage: rec.ErrorMessage}, nil
	}
	return nil, nil
}

const scheduleSelect = `
SELECT id, workspace_id, name, target_pipeline_id, target_pipeline_version,
       cron_expr, timezone, inputs_json, enabled,
       last_run_at, COALESCE(last_status, ''), last_skip_reason, COALESCE(last_run_id, ''),
       next_run_at,
       COALESCE(wake_pipeline_id, ''), COALESCE(wake_inputs_json, '{}'),
       wake_check_count, wake_fire_count,
       last_wake_at, COALESCE(last_wake_status, ''),
       COALESCE(wake_fail_closed, 0),
       COALESCE(catchup_policy, 'once'), COALESCE(last_missed_count, 0),
       COALESCE(spread_seconds, 0), COALESCE(spread_offset_seconds, 0),
       COALESCE(consecutive_failures, 0), COALESCE(max_consecutive_failures, 5),
       COALESCE(disabled_reason, ''),
       COALESCE(activation, ''),
       created_at, updated_at, deleted_at, COALESCE(chat_origin_id,''),
       COALESCE(creator_kind,''), COALESCE(creator_user_id,''), COALESCE(creator_set_at,''), COALESCE(creator_member_id,''),
       COALESCE(creator_setup_sha256,''),
       (SELECT founder_user_id FROM trigger_authors WHERE kind='routine_schedule'
          AND trigger_id=pipeline_schedules.id AND workspace_id=pipeline_schedules.workspace_id),
       (SELECT editor_user_id FROM trigger_authors WHERE kind='routine_schedule'
          AND trigger_id=pipeline_schedules.id AND workspace_id=pipeline_schedules.workspace_id)
FROM pipeline_schedules`

func scanSchedule(rs rowScanner) (*Schedule, error) {
	var (
		s             Schedule
		targetVersion sql.NullInt64
		lastRunAt     sql.NullString
		nextRunAt     sql.NullString
		lastWakeAt    sql.NullString
		deletedAt     sql.NullString
		enabled       int
		wakeFailClsd  int
		createdAt     string
		updatedAt     string
	)
	err := rs.Scan(
		&s.ID, &s.WorkspaceID, &s.Name, &s.TargetPipelineID, &targetVersion,
		&s.CronExpr, &s.Timezone, &s.InputsJSON, &enabled,
		&lastRunAt, &s.LastStatus, &s.LastSkipReason, &s.LastRunID,
		&nextRunAt,
		&s.WakePipelineID, &s.WakeInputsJSON,
		&s.WakeCheckCount, &s.WakeFireCount,
		&lastWakeAt, &s.LastWakeStatus,
		&wakeFailClsd,
		&s.CatchupPolicy, &s.LastMissedCount,
		&s.SpreadSeconds, &s.SpreadOffsetSeconds,
		&s.ConsecutiveFailures, &s.MaxConsecutiveFailures,
		&s.DisabledReason,
		&s.Activation,
		&createdAt, &updatedAt, &deletedAt, &s.ChatOriginID,
		&s.CreatorKind, &s.CreatorUserID, &s.CreatorSetAt, &s.CreatorMemberID,
		&s.CreatorSetup, &s.authors.founder, &s.authors.editor,
	)
	if err != nil {
		return nil, err
	}
	s.authors.target, s.authors.inputs, s.authors.version = s.TargetPipelineID, s.InputsJSON, targetVersion
	s.Enabled = enabled != 0
	s.WakeFailClosed = wakeFailClsd != 0
	if targetVersion.Valid {
		v := int(targetVersion.Int64)
		s.TargetPipelineVersion = &v
	}
	s.LastRunAt = parseTimePtr(lastRunAt.String)
	s.NextRunAt = parseTimePtr(nextRunAt.String)
	s.LastWakeAt = parseTimePtr(lastWakeAt.String)
	s.CreatedAt = parseTimeOrZero(createdAt)
	s.UpdatedAt = parseTimeOrZero(updatedAt)
	if deletedAt.Valid {
		t := parseTimeOrZero(deletedAt.String)
		s.DeletedAt = &t
	}
	return &s, nil
}

func generateScheduleID() string {
	ts := time.Now().UnixMilli()
	c := scheduleIDCounter.Add(1)
	tail := c % 65536
	const hexdigits = "0123456789abcdef"
	rb := make([]byte, 4)
	if _, err := rand.Read(rb); err != nil {
		for i := range rb {
			rb[i] = byte(c >> (i * 8))
		}
	}
	return "psched_c" + strconv.FormatInt(ts, 36) +
		string([]byte{
			hexdigits[(tail>>12)&0xf], hexdigits[(tail>>8)&0xf],
			hexdigits[(tail>>4)&0xf], hexdigits[tail&0xf],
		}) + hex.EncodeToString(rb)
}

var scheduleIDCounter atomic.Uint64

func nullInt(p *int) any {
	if p == nil {
		return sql.NullInt64{}
	}
	return *p
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// queueScheduledOccurrence commits admission and the schedule cursor together.
// QUEUED and SKIPPED are admission results, not execution failures or breaker events.
// Keep the oldest accepted occurrence intact; never coalesce its inputs or identity.
func (s *PipelineScheduler) queueScheduledOccurrence(ctx context.Context, sched *Schedule, target *Pipeline, in RunInput, nextRun time.Time, missedCount int) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	pending := NewPendingRunStoreTx(tx)
	pendingID := "pnd_" + in.IdempotencyKey
	existing, err := pending.Get(ctx, sched.WorkspaceID, pendingID)
	if err != nil {
		return err
	}
	confirmedRunID := ""
	status := "QUEUED"
	skipReason := ""
	if existing == nil {
		now := s.now().UTC()
		// Include a claimed but not yet linked start, so dispatch cannot open a
		// window for another waiting occurrence. Confirmed/expired/cancelled
		// starts do not occupy the waiting slot. Keep unknown claims held.
		var waiting bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
SELECT 1 FROM pending_runs
WHERE workspace_id=? AND triggered_via=? AND triggered_by_id=?
  AND ((status='pending' AND (expires_at IS NULL OR expires_at>?))
       OR (status='fired' AND COALESCE(fired_run_id,'')=''))
)`, sched.WorkspaceID, TriggeredViaSchedule, sched.ID, formatRFC3339(now)).Scan(&waiting)
		if err != nil {
			return err
		}
		if waiting {
			status = "SKIPPED"
			skipReason = ScheduleSkipCapacity
			missedCount++ // The current occurrence, in addition to catch-up misses.
		} else {
			pin := sched.TargetPipelineVersion
			authors := sched.authors
			if pin == nil {
				pin, err = authors.schedulePin(ctx, tx, sched.WorkspaceID, sched.ID, target.ID)
				if err != nil {
					return err
				}
			}
			expires := now.Add(time.Hour)
			_, _, err = pending.Enqueue(ctx, PendingRun{
				ID: pendingID, WorkspaceID: sched.WorkspaceID, PipelineID: target.ID, PipelineSlug: target.Slug,
				RunID: NewRunID(), IdempotencyKey: in.IdempotencyKey, DueAt: in.DueAt, ReasonCode: "routine_capacity",
				InputsJSON: sched.InputsJSON, FireAt: now, ExpiresAt: &expires,
				PinnedVersion: pin, ChatOriginID: sched.ChatOriginID,
				TriggeredVia: TriggeredViaSchedule, TriggeredByID: sched.ID,
			})
			if err != nil {
				return err
			}
			if err := authors.record(ctx, tx, "pending", pendingID, sched.WorkspaceID, sched.ID); err != nil {
				return err
			}
		}
	} else {
		confirmedRunID = existing.FiredRunID
	}
	now := tsformat.Format(s.now())
	cursor := tsformat.Format(nextRun)
	result, err := tx.ExecContext(ctx, `UPDATE pipeline_schedules
SET last_run_at=?,last_status=?,last_skip_reason=?,last_run_id=?,
    next_run_at=CASE WHEN next_run_at IS NULL OR next_run_at < ? THEN ? ELSE next_run_at END,
    last_missed_count=?,updated_at=?
WHERE workspace_id=? AND id=? AND deleted_at IS NULL`, now, status, skipReason, nullStr(confirmedRunID), cursor, cursor, missedCount, now, sched.WorkspaceID, sched.ID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	NotifyPendingRuns(s.store.db)
	return nil
}

// Read the pin and the definition in one snapshot. A strict save can pin a
// schedule after the tick listed it, or a waiting start after its claim.
func (s *Store) loadRunSelection(ctx context.Context, in *RunInput) (*Pipeline, error) {
	// Run now carries the host schedule marker without a cron due time.
	if in.resume || in.PinnedVersion != nil || in.pendingID == "" && (in.TriggeredVia != TriggeredViaSchedule || (in.DueAt == nil && in.ArtifactScheduleID == "")) {
		return s.loadGenericSelected(ctx, in.PipelineID, in.WorkspaceID, in.PinnedVersion)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, NewStartCheckFailed(err)
	}
	defer tx.Rollback()
	if in.pendingID != "" {
		err = tx.QueryRowContext(ctx, `SELECT pinned_version FROM pending_runs
			WHERE workspace_id=? AND id=? AND pipeline_id=?`,
			in.WorkspaceID, in.pendingID, in.PipelineID).Scan(&in.PinnedVersion)
	} else {
		in.PinnedVersion, err = in.cronOrigin.schedulePin(ctx, tx, in.WorkspaceID, in.TriggeredByID, in.PipelineID)
	}
	if err != nil {
		return nil, NewStartCheckFailed(err)
	}
	return loadGenericSelected(ctx, tx, in.PipelineID, in.WorkspaceID, in.PinnedVersion)
}
