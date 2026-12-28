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
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/triggerauthor"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Sentinel errors returned by Store. Wrap with %w if you need to add
// context; callers can errors.Is against these.
var (
	ErrNotFound          = errors.New("pipeline: not found")
	ErrSlugConflict      = errors.New("pipeline: slug already exists in workspace")
	ErrOwnerCrewMismatch = errors.New("pipeline: routine belongs to another crew")
	// ErrAuthorCrewUnknown refuses a save whose author crew is not a crew of
	// the routine's workspace. Steps run in the author crew's context.
	ErrAuthorCrewUnknown = errors.New("pipeline: author crew is not in this workspace")
	ErrRoutineChanged    = errors.New("pipeline: the routine changed while this was being checked")
	ErrTestRunGateFailed = errors.New("pipeline: save requires a fresh, passing test_run")
	// ErrRoutineNotActive is the governance airbag enforced INSIDE the
	// executor: a real run (ModeRun) of a routine that is not 'active'
	// (proposed → awaiting approval, disabled → admin airbag) is refused.
	// Enforcing it at the executor — not only at the HTTP handlers — closes
	// the cron / webhook / batch / deferred-dispatch paths that call
	// executor.Run directly and would otherwise bypass the status gate.
	ErrRoutineNotActive = errors.New("pipeline: routine is not active")
)

// testRunFreshness is how recently a test_run must have passed for the
// save endpoint to accept it. The save handler enforces this; the
// store records the timestamp so any later read can show "tested 4
// minutes ago" or warn that the test is stale before re-edit.
const testRunFreshness = 5 * time.Minute

// Store wraps the pipelines table with the operations the executor,
// sidecar handlers, and main API need. All methods take a context so
// long-running queries (e.g. a workspace with thousands of pipelines)
// can be cancelled when the request is.
type Store struct {
	db *sql.DB
	// now is injectable so timestamp-ordering tests (#2294) can drive two
	// writes at exact, colliding instants instead of racing a real clock —
	// same pattern as TrustGrantStore.now in trust_grants.go.
	now func() time.Time
	// auditJournal, when wired, signs approvals with the configured key.
	// Without it they are appended with the default one.
	auditJournal journal.TransactionEmitter
}

// SetAuditJournal wires the configured journal writer for approvals.
func (s *Store) SetAuditJournal(j journal.TransactionEmitter) { s.auditJournal = j }

// NewStore returns a Store backed by the given DB handle. The handle
// must already be open and migrated to v78 or later.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now}
}

// purgeJournalWhere selects one routine's journal entries. Args: workspace_id,
// pipeline id. The json_valid and IS NOT NULL terms repeat the partial
// predicate of idx_journal_ws_pipeline_ts so the planner can seek it.
const purgeJournalWhere = `workspace_id = ? AND json_valid(payload)
	AND json_extract(payload, '$.pipeline_id') IS NOT NULL
	AND json_extract(payload, '$.pipeline_id') = ?`

// purgeJournalForPipeline deletes every journal entry of the workspace carrying the given
// pipeline_id and, in the SAME transaction, writes a signed chain checkpoint
// per workspace committing to the removed (seq, entry_hash). Without the
// checkpoint the mid-chain deletion would surface as tampering in
// journal.VerifyChain. The signing key is derived from ENCRYPTION_KEY, the same
// key the emit + verify paths use, so an attacker with DB write cannot forge a
// checkpoint to hide their own deletions.
//
// The routine's entries live in its own workspace. purgeJournalWhere matches
// them through idx_journal_ws_pipeline_ts, so the purge does not read and
// parse every journal entry of every workspace while it holds the writer.
func purgeJournalForPipeline(ctx context.Context, tx *sql.Tx, workspaceID, pipelineID string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT workspace_id, seq, COALESCE(entry_hash,'')
		   FROM journal_entries WHERE `+purgeJournalWhere,
		workspaceID, pipelineID)
	if err != nil {
		return fmt.Errorf("pipeline: read stale journal on resurrect: %w", err)
	}
	perWS := map[string][]journal.RemovedEntry{}
	for rows.Next() {
		var ws, hash string
		var seq int64
		if err := rows.Scan(&ws, &seq, &hash); err != nil {
			rows.Close()
			return fmt.Errorf("pipeline: scan stale journal row: %w", err)
		}
		perWS[ws] = append(perWS[ws], journal.RemovedEntry{Seq: seq, Hash: hash})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("pipeline: iterate stale journal: %w", err)
	}
	rows.Close()

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM journal_entries WHERE `+purgeJournalWhere,
		workspaceID, pipelineID,
	); err != nil {
		return fmt.Errorf("pipeline: purge stale journal on resurrect: %w", err)
	}

	keys, err := journal.SigningKeysForContext(ctx)
	if err != nil {
		return err
	}
	for ws, removed := range perWS {
		if err := journal.WriteChainCheckpointWithKeys(ctx, tx, keys, ws, removed); err != nil {
			return fmt.Errorf("pipeline: checkpoint stale journal purge: %w", err)
		}
	}
	return nil
}

// checkAuthorCrewTx covers every door that saves a routine. A removed crew
// still counts as the workspace's own, so its routines stay editable.
func checkAuthorCrewTx(ctx context.Context, tx *sql.Tx, in SaveInput) error {
	return authorCrewInWorkspace(ctx, tx, in.WorkspaceID, in.Author.CrewID)
}

func authorCrewInWorkspace(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, workspaceID, crewID string) error {
	if crewID == "" {
		return nil
	}
	var known bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crews WHERE id = ? AND workspace_id = ?)`,
		crewID, workspaceID).Scan(&known); err != nil {
		return fmt.Errorf("pipeline: check author crew: %w", err)
	}
	if !known {
		return ErrAuthorCrewUnknown
	}
	return nil
}

// Save persists a new pipeline OR upserts an existing one (matched by
// workspace_id + slug). The test-run gate is enforced here: if
// in.LastTestRunPassed is false, the save is rejected. The handler is
// responsible for calling test_run first and threading the result in.
//
// Returns the saved Pipeline (with generated id and timestamps) so
// the caller can echo the canonical representation back to the agent.
func (s *Store) Save(ctx context.Context, in SaveInput) (*Pipeline, error) {
	p, _, err := s.save(ctx, in, nil)
	return p, err
}

// SaveWithTrigger is Save plus an optional trigger, created in the SAME
// transaction as the routine + version write (PRD-ISSUES-AND-ROUTINES-2026
// §13.1, work package B8, #2359): routine, version and trigger commit
// together, or none of them do — a bad cron expression or timezone rolls
// back the whole save, not just the trigger half. trigger == nil, or
// trigger.Kind == TriggerKindManual, behaves exactly like Save.
//
// Returns the created Schedule when trigger.Kind == TriggerKindSchedule,
// else nil — there is nothing else to return yet (webhook and
// automation-binding triggers are a follow-up; see TriggerInput).
func (s *Store) SaveWithTrigger(ctx context.Context, in SaveInput, trigger *TriggerInput) (*Pipeline, *Schedule, error) {
	return s.save(ctx, in, trigger)
}

func (s *Store) save(ctx context.Context, in SaveInput, trigger *TriggerInput) (*Pipeline, *Schedule, error) {
	if in.WorkspaceID == "" {
		return nil, nil, errors.New("pipeline: workspace_id required")
	}
	if in.Slug == "" {
		return nil, nil, errors.New("pipeline: slug required")
	}
	if in.DefinitionJSON == "" {
		return nil, nil, errors.New("pipeline: definition_json required")
	}
	if !in.LastTestRunPassed {
		return nil, nil, ErrTestRunGateFailed
	}
	// Freshness check uses time.Since (server clock) so a caller
	// cannot mint a passing gate by claiming a stale timestamp.
	// Future timestamps are also rejected — without this check, a
	// claim of last_test_run_at = "year 9999" would always look
	// fresh because Since returns negative durations. We allow a
	// small clock-skew tolerance (1 minute) so distributed callers
	// with mildly drifting clocks don't get spurious failures.
	if in.LastTestRunAt == nil {
		return nil, nil, ErrTestRunGateFailed
	}
	since := time.Since(*in.LastTestRunAt)
	if since > testRunFreshness || since < -1*time.Minute {
		return nil, nil, ErrTestRunGateFailed
	}
	if in.Author.Via == "" {
		in.Author.Via = AuthoredViaAgent
	}
	if in.DSLVersion == "" {
		in.DSLVersion = "1.0"
	}
	// Governance status: empty means "live". The save handlers set
	// 'proposed' for risky routines so they land in the maker-checker queue.
	status := in.Status
	if status == "" {
		status = "active"
	}

	hash := definitionHash(in.DefinitionJSON)
	now := s.now().UTC()

	// Look up existing row by (workspace_id, slug). If present,
	// update in place (preserving id, created_at, invocation_count
	// — those should never reset on a plain edit). If absent, insert
	// new. UNIQUE(workspace_id, slug) counts soft-deleted rows too, so
	// this also matches a tombstoned row — see the wasDeleted handling
	// below for why THAT case resets invocation stats and journal
	// history instead of preserving them.
	existingID, existingCreatedAt, wasDeleted, err := s.findIDBySlug(ctx, in.WorkspaceID, in.Slug)
	switch {
	case errors.Is(err, ErrNotFound):
		if in.Expected != nil {
			return nil, nil, ErrNotFound
		}
		// fall through to insert
	case err != nil:
		return nil, nil, fmt.Errorf("pipeline: lookup existing slug: %w", err)
	default:
		// update path — wraps the in-place UPDATE + the
		// pipeline_versions insert in a single transaction so the
		// head pointer and the immutable history row land
		// atomically. Without this, a crash between the two writes
		// would leave the head pointing at a version row that
		// doesn't exist (or vice versa).
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("pipeline: begin tx: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		// It may have been deleted or brought back since it was looked up.
		var deletedAt sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM pipelines WHERE id = ?`, existingID).Scan(&deletedAt); errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrRoutineChanged
		} else if err != nil {
			return nil, nil, fmt.Errorf("pipeline: read existing routine: %w", err)
		}
		wasDeleted = deletedAt.Valid
		// The caller checked this before validating; the routine may have
		// appeared or changed hands since.
		if in.OwnerCrewID != nil {
			var foreign bool
			if err := tx.QueryRowContext(ctx,
				`SELECT deleted_at IS NULL AND COALESCE(author_crew_id, '') <> ? FROM pipelines WHERE id = ?`,
				*in.OwnerCrewID, existingID).Scan(&foreign); err != nil {
				return nil, nil, fmt.Errorf("pipeline: read owner crew: %w", err)
			}
			if foreign {
				return nil, nil, ErrOwnerCrewMismatch
			}
		}
		if err := checkAuthorCrewTx(ctx, tx, in); err != nil {
			return nil, nil, err
		}
		if in.Reviewed != nil {
			if err := in.Reviewed.unchanged(ctx, tx, existingID); err != nil {
				return nil, nil, err
			}
		}
		if err := checkSavedPublicationCalls(ctx, tx, in.WorkspaceID, in.DefinitionJSON); err != nil {
			return nil, nil, err
		}
		if err := bindSaveOrigin(ctx, tx, &in, existingID); err != nil {
			return nil, nil, err
		}
		if err := checkExpectedTx(ctx, tx, in, existingID, hash); err != nil {
			return nil, nil, err
		}
		// Read inside the tx so the "did the recipe change" question and the
		// write that answers it cannot straddle another writer.
		var existingDefinition string
		if err := tx.QueryRowContext(ctx,
			`SELECT definition_json FROM pipelines WHERE id = ?`, existingID,
		).Scan(&existingDefinition); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("pipeline: read existing definition: %w", err)
		}
		if err := s.consumeDraftTx(ctx, tx, in); err != nil {
			return nil, nil, err
		}
		// Disable-airbag invariant: a routine an OWNER/ADMIN explicitly
		// 'disabled' must stay disabled across an edit. statusForRisk only
		// ever yields 'active'/'proposed', so without this a plain re-save
		// (user OR agent re-author) would silently revive a killed routine,
		// bypassing the OWNER/ADMIN-only enable gate. Re-enable is the
		// deliberate path (SetStatus via the enable handler), not a save.
		var existingStatus string
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(status, 'active') FROM pipelines WHERE id = ?`, existingID,
		).Scan(&existingStatus); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("pipeline: read existing status: %w", err)
		}
		if existingStatus == "disabled" {
			status = "disabled"
		}

		// A resurrection (row was tombstoned) additionally resets the
		// invocation counters and purges the old incarnation's journal
		// history. UNIQUE(workspace_id, slug) forces this row to be
		// reused rather than freshly inserted, but from the caller's
		// perspective (e.g. `crewship seed --nuke` followed by reseed,
		// or an agent recreating a routine under a deleted slug) this
		// IS a new routine — it must not show up with someone else's
		// stale "N invocations, last FAILED" history attached before it
		// has ever actually run.
		if in.Agent != nil {
			if err := in.Agent.keepPlannedVersion(ctx, tx, in, existingID, wasDeleted, hash); err != nil {
				return nil, nil, err
			}
		}
		resurrectClause := ""
		if wasDeleted {
			resurrectClause = `, invocation_count = 0, last_invoked_at = NULL, last_invocation_status = NULL`
		}
		_, err = tx.ExecContext(ctx, `
UPDATE pipelines SET
    name = ?,
    description = CASE WHEN ? THEN description ELSE ? END,
    dsl_version = ?, definition_json = ?, definition_hash = ?,
    publication_authority_fingerprint = 'legacy-trusted:v1',
    author_crew_id = ?,
    -- Empty means "the save did not mention it", not "clear it". The field
    -- became load-bearing with the crewship step kind (it is the agent every
    -- verb acts as), while several save clients predate that and never send
    -- it: the dashboard's rename and duplicate payloads, the manifest's
    -- buildSaveBody. Writing it unconditionally made a rename silently unset
    -- the acting agent, after which the routine kept working in a quieter,
    -- wronger way — audit rows filed under "system", and no actor for the
    -- delegation cap to measure from. Clearing it deliberately gets an
    -- explicit door if anything ever needs one. An agent that is not in the
    -- crew this save names does not stay: the routine moved away from it.
    author_agent_id = COALESCE(NULLIF(?, ''), CASE WHEN ? = '' OR EXISTS(
        SELECT 1 FROM agents WHERE id = pipelines.author_agent_id AND crew_id = ?) THEN author_agent_id END),
    author_user_id = ?, author_chat_id = ?, author_run_id = ?,
    authored_via = ?, imported_from_url = ?,
    last_test_run_at = ?, last_test_run_passed = 1,
    execution_tier_json = ?,
    status = ?,
    updated_at = ?,
    deleted_at = NULL`+resurrectClause+`
WHERE id = ?`,
			in.Name, in.PreserveDescription && !wasDeleted, nullStr(in.Description),
			in.DSLVersion, in.DefinitionJSON, hash,
			nullStr(in.Author.CrewID), nullStr(in.Author.AgentID), in.Author.CrewID, in.Author.CrewID, nullStr(in.Author.UserID),
			nullStr(in.Author.ChatID), nullStr(in.Author.RunID),
			string(in.Author.Via), nullStr(in.Author.ImportedURL),
			tsformat.Format(*in.LastTestRunAt),
			nullStr(in.ExecutionTierJSON),
			status,
			tsformat.Format(now),
			existingID,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("pipeline: update: %w", err)
		}

		if wasDeleted {
			if err := dropApprovalsTx(ctx, tx, existingID); err != nil {
				return nil, nil, err
			}
			// This purge deletes mid-chain journal rows, so it must sign a
			// checkpoint covering them (per workspace) or the resulting seq gap
			// would later read as tampering in VerifyChain.
			if err := purgeJournalForPipeline(ctx, tx, in.WorkspaceID, existingID); err != nil {
				return nil, nil, err
			}
		}

		// Append a new version row (or no-op if hash matches).
		// SaveVersion handles dedup against existing versions, so
		// re-saving identical bytes is idempotent.
		if err := s.saveVersionTx(ctx, tx, existingID, in, hash, now); err != nil {
			return nil, nil, fmt.Errorf("pipeline: save version (update): %w", err)
		}
		if err := s.approveSavedTx(ctx, tx, in, existingID, status); err != nil {
			return nil, nil, err
		}

		// Trigger, inside the SAME tx: a bad cron/timezone here rolls back
		// the update and the version row above with it (B8's atomicity
		// accept line), not just the trigger.
		sched, err := s.createTriggerTx(ctx, tx, in, existingID, trigger)
		if err != nil {
			return nil, nil, fmt.Errorf("pipeline: save trigger (update): %w", err)
		}

		// Schedule-preset gate (#2495). Every door that changes an active
		// recipe lands here — publish, plain save, internal/agent save,
		// import, manifest apply — so this is where the check belongs rather
		// than inside consumeDraftTx's publication branch.
		//
		// AFTER createTriggerTx on purpose. The question is "after this save,
		// can every enabled unpinned plan still run?", and a save that
		// carries a trigger rewrites its own plan's preset in this same
		// transaction. Checked before the trigger, such a save would be
		// refused for a preset it was in the middle of fixing — and since the
		// preset cannot be fixed on its own either (it would not satisfy the
		// recipe still published at that moment), a schema change and its
		// plan would deadlock each other. Checked here, changing both
		// together is the way through.
		//
		// Skipped when the definition is byte-identical: a rename or a
		// description edit must not start failing over a preset that was
		// already imperfect before this gate existed.
		if existingDefinition != in.DefinitionJSON {
			if err := s.checkSchedulePresetsTx(ctx, tx, existingID, in.DefinitionJSON); err != nil {
				return nil, nil, err
			}
		}

		if err := tx.Commit(); err != nil {
			return nil, nil, fmt.Errorf("pipeline: commit: %w", err)
		}
		p, err := s.GetByID(ctx, existingID)
		return p, sched, err
	}

	if in.Reviewed != nil && in.Reviewed.live != nil {
		return nil, nil, ErrRoutineChanged
	}
	id := generatePipelineID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("pipeline: begin tx (insert): %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkAuthorCrewTx(ctx, tx, in); err != nil {
		return nil, nil, err
	}
	if err := checkSavedPublicationCalls(ctx, tx, in.WorkspaceID, in.DefinitionJSON); err != nil {
		return nil, nil, err
	}
	if err := bindSaveOrigin(ctx, tx, &in, ""); err != nil {
		return nil, nil, err
	}
	if err := s.consumeDraftTx(ctx, tx, in); err != nil {
		return nil, nil, err
	}
	if in.Agent != nil {
		if err := in.Agent.keepPlannedVersion(ctx, tx, in, "", false, hash); err != nil {
			return nil, nil, err
		}
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO pipelines (
    id, workspace_id, slug, name, description, dsl_version,
    definition_json, definition_hash,
    ephemeral, workspace_visible, invocation_count,
    author_crew_id, author_agent_id, author_user_id, author_chat_id, author_run_id,
    authored_via, imported_from_url,
    last_test_run_at, last_test_run_passed,
    execution_tier_json,
    status,
    created_at, updated_at
) VALUES (
    ?, ?, ?, ?, ?, ?,
    ?, ?,
    0, 1, 0,
    ?, ?, ?, ?, ?,
    ?, ?,
    ?, 1,
    ?,
    ?,
    ?, ?
)`,
		id, in.WorkspaceID, in.Slug, in.Name, nullStr(in.Description), in.DSLVersion,
		in.DefinitionJSON, hash,
		nullStr(in.Author.CrewID), nullStr(in.Author.AgentID), nullStr(in.Author.UserID),
		nullStr(in.Author.ChatID), nullStr(in.Author.RunID),
		string(in.Author.Via), nullStr(in.Author.ImportedURL),
		tsformat.Format(*in.LastTestRunAt),
		nullStr(in.ExecutionTierJSON),
		status,
		tsformat.Format(now), tsformat.Format(now),
	)
	if err != nil {
		// SQLite UNIQUE constraint surfaces as a "constraint failed"
		// error string; map it to ErrSlugConflict so callers can
		// distinguish "duplicate slug" from generic DB failures and
		// return a proper 409 response.
		if isUniqueViolation(err) {
			return nil, nil, ErrSlugConflict
		}
		return nil, nil, fmt.Errorf("pipeline: insert: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE pipelines SET chat_origin_id=? WHERE id=?`, nullableStr(in.ChatOriginID), id); err != nil {
		return nil, nil, err
	}
	// Append v1 to pipeline_versions in the same transaction so a
	// new pipeline always has a version row from the start.
	if err := s.saveVersionTx(ctx, tx, id, in, hash, now); err != nil {
		return nil, nil, fmt.Errorf("pipeline: save version (insert): %w", err)
	}
	if err := s.approveSavedTx(ctx, tx, in, id, status); err != nil {
		return nil, nil, err
	}

	// Trigger, inside the SAME tx as the insert above (B8, #2359): the
	// rollback test proves a bad cron/timezone leaves NEITHER the pipeline
	// NOR its v1 version behind.
	sched, err := s.createTriggerTx(ctx, tx, in, id, trigger)
	if err != nil {
		return nil, nil, fmt.Errorf("pipeline: save trigger (insert): %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("pipeline: commit (insert): %w", err)
	}
	_ = existingCreatedAt // silence unused (kept for future audit log surface)

	p, err := s.GetByID(ctx, id)
	return p, sched, err
}

// createTriggerTx creates or updates the optional trigger accompanying a
// routine save (B8, #2359) through tx — the same transaction as the
// routine + version write above, so a failure here rolls back both.
// trigger == nil, or trigger.Kind == TriggerKindManual (an explicit "no
// trigger, on purpose"), is a no-op.
//
// Uses upsertTriggerSchedule, not a plain insert: the routine-author skill
// tells agents to send `trigger` on every save, so a re-save of the same
// routine must update its ONE atomic-authoring-owned schedule rather than
// insert another enabled row that would fire the routine twice per
// cadence (code-review fix — the original version always inserted).
func (s *Store) createTriggerTx(ctx context.Context, tx *sql.Tx, in SaveInput, pipelineID string, trigger *TriggerInput) (*Schedule, error) {
	if trigger == nil || trigger.Kind == "" || trigger.Kind == TriggerKindManual {
		return nil, nil
	}
	// A trigger carries a preset, and a preset the recipe would refuse at
	// dispatch must not be storable (#2496). Same function the run path
	// uses, against the definition THIS save is publishing — so a recipe and
	// the trigger created alongside it can never disagree from the moment
	// they land. ErrInvalidTrigger keeps the existing 422 mapping on both
	// save doors. A definition that no longer parses is left to the
	// executor to surface rather than blamed on the trigger.
	if dsl, perr := Parse([]byte(in.DefinitionJSON)); perr == nil {
		// Deliberately not gated on a non-empty preset: a trigger that
		// supplies NOTHING to a recipe with a required input is the
		// unsatisfiable plan this check exists for, and skipping the empty
		// case would let exactly that one through.
		if verr := ValidateFormInputs(dsl, trigger.Inputs); verr != nil {
			return nil, fmt.Errorf("%w: %s", ErrInvalidTrigger, verr.Error())
		}
	}
	if trigger.Agent != nil {
		err := checkAgentCrew(ctx, tx, trigger.Agent, in.WorkspaceID, pipelineID)
		if errors.As(err, &trigger.Kept) {
			return triggerSchedule(ctx, tx, in.WorkspaceID, pipelineID)
		}
		if err != nil {
			return nil, err
		}
	}
	if trigger.Kind == TriggerKindOnce && trigger.Agent != nil {
		strict, err := trigger.Agent.strict(ctx, tx)
		if err != nil {
			return nil, err
		}
		if strict {
			trigger.Kept = &ScheduleKept{ScheduleKeptStrict}
			return nil, nil
		}
	}
	if trigger.Kind == TriggerKindOnce {
		now := s.now().UTC()
		if !trigger.FireAt.After(now) || trigger.FireAt.After(now.AddDate(2, 0, 0)) {
			return nil, fmt.Errorf("%w: one-time date must be in the future within two years", ErrInvalidTrigger)
		}
		if trigger.Activation == TriggerActivationDraft || (in.Status != "" && in.Status != "active") {
			return nil, fmt.Errorf("%w: approve the routine before scheduling a one-time start", ErrInvalidTrigger)
		}
		inputs, err := json.Marshal(trigger.Inputs)
		if err != nil {
			return nil, err
		}
		if string(inputs) == "null" {
			inputs = []byte("{}")
		}
		var pinnedVersion int
		if err := tx.QueryRowContext(ctx, `SELECT head_version FROM pipelines WHERE id=?`, pipelineID).Scan(&pinnedVersion); err != nil {
			return nil, fmt.Errorf("pipeline: read head version: %w", err)
		}
		if pinnedVersion < 1 {
			return nil, fmt.Errorf("%w: publish an archived version before scheduling", ErrInvalidTrigger)
		}
		if err := checkGenericTrigger(ctx, tx, in.WorkspaceID, pipelineID, &pinnedVersion); err != nil {
			return nil, err
		}
		id := "pnd_once_" + pipelineID
		origin, err := onceTriggerOrigin(ctx, tx, in, trigger, id)
		if err != nil {
			return nil, fmt.Errorf("pipeline: one-time start origin: %w", err)
		}
		// Before the row: accepting the start copies who set it up.
		saver := ""
		if trigger.CreatorKind == ScheduleCreatorHuman {
			saver = trigger.CreatorUserID
		}
		if err := triggerauthor.Save(ctx, tx, triggerauthor.RoutineOnce, id, in.WorkspaceID, saver); err != nil {
			return nil, err
		}
		// Stable authoring identity makes a repeated save update one pending
		// start. A consumed/cancelled start is never rearmed by editing a
		// recipe. A fired start can be scheduled again for a new future date;
		// an explicitly cancelled start requires a new scheduling action.
		result, err := tx.ExecContext(ctx, `INSERT INTO pending_runs
          (id,workspace_id,pipeline_id,pipeline_slug,inputs_json,tags_json,metadata_json,priority,fire_at,invoking_user_id,triggered_via,triggered_by_id,pinned_version,chat_origin_id,status,reason_code,created_at,updated_at)
          VALUES (?,?,?,?,?,'[]','{}',0,?,?,'schedule',?,?,?,'pending','scheduled',datetime('now','subsec'),datetime('now','subsec'))
          ON CONFLICT(id) DO UPDATE SET fire_at=excluded.fire_at,inputs_json=excluded.inputs_json,pinned_version=excluded.pinned_version,chat_origin_id=excluded.chat_origin_id,status='pending',reason_code='scheduled',dispatch_attempts=0,last_error='',next_attempt_at=NULL,fired_run_id=NULL,updated_at=excluded.updated_at
          WHERE (pending_runs.status='pending' AND pending_runs.dispatch_attempts=0) OR (pending_runs.status='fired' AND pending_runs.fire_at <> excluded.fire_at)`, id, in.WorkspaceID, pipelineID, in.Slug, string(inputs), tsformat.Format(trigger.FireAt), nullableStr(in.Author.UserID), id, pinnedVersion, nullableStr(origin))
		if err != nil {
			return nil, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return nil, fmt.Errorf("%w: this one-time start has already been consumed; create a new scheduled start", ErrInvalidTrigger)
		}
		return nil, nil
	}
	if trigger.Kind != TriggerKindSchedule {
		return nil, fmt.Errorf("%w: unsupported trigger kind %q (must be %q or %q)",
			ErrInvalidTrigger, trigger.Kind, TriggerKindSchedule, TriggerKindManual)
	}
	name := trigger.Name
	if name == "" {
		name = in.Name
	}
	schedIn := SaveScheduleInput{
		ChatOriginID:           in.ChatOriginID,
		WorkspaceID:            in.WorkspaceID,
		Name:                   name,
		TargetPipelineID:       pipelineID,
		CronExpr:               trigger.CronExpr,
		Timezone:               trigger.Timezone,
		Inputs:                 trigger.Inputs,
		Enabled:                trigger.Activation != TriggerActivationDraft,
		CatchupPolicy:          trigger.CatchupPolicy,
		MaxConsecutiveFailures: trigger.MaxConsecutiveFailures,
		Activation:             trigger.Activation,
		CreatorKind:            trigger.CreatorKind,
		CreatorUserID:          trigger.CreatorUserID,
		Agent:                  trigger.Agent,
	}
	schedule, err := upsertTriggerSchedule(ctx, tx, schedIn)
	if errors.As(err, &trigger.Kept) {
		return triggerSchedule(ctx, tx, in.WorkspaceID, pipelineID)
	}
	if err != nil {
		return nil, err
	}
	// Upsert retains an existing numeric pin and wake target. Validate those
	// actual stored selections, rather than the unpinned authoring input.
	if err := CheckGenericScheduleIn(ctx, tx, in.WorkspaceID, schedule.ID); err != nil {
		return nil, err
	}
	return schedule, nil
}

// saveVersionTx is the in-transaction variant of SaveVersion used by
// Save's atomic dual-write. Falls through silently when the
// pipeline_versions table is missing — Save was working fine pre-v79
// and we don't want to break tests that use the older minimal
// schema. Production builds always have v79 applied.
func (s *Store) saveVersionTx(ctx context.Context, tx *sql.Tx, pipelineID string, in SaveInput, hash string, now time.Time) error {
	// Detect dedup: if a row already exists with this hash, we don't
	// insert a new one — but head_version must REPOINT at that row
	// (#996). The caller just wrote this content into
	// pipelines.definition_json, so skipping the head update would
	// leave head_version at the previous version while different
	// content runs (the A→B→A edit cycle), and every head-derived
	// surface (versions UI/CLI, pinned-run bookkeeping) would lie.
	var existingVersion int
	if err := tx.QueryRowContext(ctx,
		`SELECT version FROM pipeline_versions WHERE pipeline_id = ? AND definition_hash = ? AND authority_fingerprint = 'legacy-trusted:v1' LIMIT 1`,
		pipelineID, hash,
	).Scan(&existingVersion); err == nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE pipelines SET head_version = ? WHERE id = ?`, existingVersion, pipelineID,
		); err != nil {
			return fmt.Errorf("repoint head (dedup): %w", err)
		}
		if err := bindVersionOrigin(ctx, tx, in, pipelineID, existingVersion); err != nil {
			return fmt.Errorf("version origin (dedup): %w", err)
		}
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		// Likely "no such table: pipeline_versions" on pre-v79
		// test schemas. Surface that as a soft skip so older
		// tests using the minimal schema continue to pass.
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("hash lookup: %w", err)
	}

	// Compute next version number inside the tx.
	var head int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM pipeline_versions WHERE pipeline_id = ?`,
		pipelineID,
	).Scan(&head); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("max version: %w", err)
	}
	newVersion := head + 1
	parentVal := sql.NullInt64{}
	if head > 0 {
		parentVal = sql.NullInt64{Int64: int64(head), Valid: true}
	}

	authorType := "agent"
	authorID := in.Author.AgentID
	if in.Author.Via == AuthoredViaUser {
		authorType = "user"
		authorID = in.Author.UserID
	} else if in.Author.Via == AuthoredViaImported {
		authorType = "imported"
		authorID = in.Author.ImportedURL
	}
	if authorID == "" {
		authorID = "unknown"
	}

	changeSummary := sql.NullString{}
	if s := sanitizeChangeSummary(in.ChangeSummary); s != "" {
		changeSummary = sql.NullString{String: s, Valid: true}
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO pipeline_versions (
    id, pipeline_id, version, definition_json, definition_hash,
    author_type, author_id, parent_version, change_summary, created_at, chat_origin_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		generateVersionID(), pipelineID, newVersion, in.DefinitionJSON, hash,
		authorType, authorID, parentVal, changeSummary,
		tsformat.Format(now), nullableStr(in.ChatOriginID),
	)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("insert version: %w", err)
	}
	// Bump pipelines.head_version too.
	if _, err := tx.ExecContext(ctx,
		`UPDATE pipelines SET head_version = ? WHERE id = ?`, newVersion, pipelineID,
	); err != nil {
		return fmt.Errorf("update head: %w", err)
	}
	return nil
}

// GetByID returns the pipeline with the given id, or ErrNotFound if
// no row matches or the row is soft-deleted.
func (s *Store) GetByID(ctx context.Context, id string) (*Pipeline, error) {
	return s.scanOne(ctx, `
SELECT `+pipelineColumns+` FROM pipelines
WHERE id = ? AND deleted_at IS NULL`, id)
}

// GetBySlug returns the workspace-scoped pipeline with the given slug,
// or ErrNotFound. Used by /pipelines/{slug}/run.
func (s *Store) GetBySlug(ctx context.Context, workspaceID, slug string) (*Pipeline, error) {
	return s.scanOne(ctx, `
SELECT `+pipelineColumns+` FROM pipelines
WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`, workspaceID, slug)
}

// List returns pipelines matching the filter. Zero limit means "no
// limit" but we cap at 500 to keep the [AVAILABLE PIPELINES] block
// from exploding system prompts.
func (s *Store) List(ctx context.Context, f ListFilters) ([]*Pipeline, error) {
	if f.WorkspaceID == "" {
		return nil, errors.New("pipeline: workspace_id required for list")
	}

	var (
		conds = []string{"workspace_id = ?", "deleted_at IS NULL"}
		args  = []any{f.WorkspaceID}
	)
	if !f.IncludeEphemeral {
		conds = append(conds, "ephemeral = 0")
	}
	if !f.IncludeHidden {
		conds = append(conds, "workspace_visible = 1")
	}
	if f.AuthorCrewID != "" {
		conds = append(conds, "author_crew_id = ?")
		args = append(args, f.AuthorCrewID)
	}
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, f.Status)
	}

	var orderBy string
	switch f.OrderBy {
	case OrderByRecent:
		orderBy = "ORDER BY COALESCE(last_invoked_at, created_at) DESC, name ASC, id ASC"
	case OrderByName:
		orderBy = "ORDER BY name ASC, id ASC"
	default:
		orderBy = "ORDER BY invocation_count DESC, name ASC, id ASC"
	}

	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}

	q := fmt.Sprintf(`
SELECT %s FROM pipelines
WHERE %s
%s
LIMIT %d`, pipelineColumns, strings.Join(conds, " AND "), orderBy, limit)
	if f.Offset > 0 {
		q += fmt.Sprintf(" OFFSET %d", f.Offset)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("pipeline: list: %w", err)
	}
	defer rows.Close()

	var out []*Pipeline
	for rows.Next() {
		p, err := scanPipeline(rows)
		if err != nil {
			return nil, fmt.Errorf("pipeline: scan: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SoftDelete marks the pipeline as deleted without removing the row.
// Existing pipeline_runs in journal_entries remain valid (they
// reference id), and the row is excluded from List / GetBySlug /
// GetByID via the deleted_at IS NULL guard.
func (s *Store) SoftDelete(ctx context.Context, id string) error {
	now := tsformat.Format(s.now())
	// One transaction, both tables: the routine's schedules are part of
	// what "deleted" means (#2573). Committing the pipeline soft-delete
	// alone would leave enabled rows in pipeline_schedules pointing at a
	// deleted routine — the scheduler would fire them, fail to load the
	// target and alert every tick until the circuit breaker tripped, and
	// the schedules list would show a row with an empty routine column.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pipeline: soft delete: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE pipelines SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		now, now, id)
	if err != nil {
		return fmt.Errorf("pipeline: soft delete: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	// Nor does any approval of its versions outlive it.
	if err := dropApprovalsTx(ctx, tx, id); err != nil {
		return err
	}
	// Cascade on target_pipeline_id only. wake_pipeline_id is a probe
	// whose absence has its own fail-open/fail-closed semantics in
	// runWakeCheck — deleting the probe is not deleting the schedule.
	if _, err := tx.ExecContext(ctx,
		`UPDATE pipeline_schedules
		    SET deleted_at = ?, updated_at = ?, enabled = 0
		  WHERE target_pipeline_id = ? AND deleted_at IS NULL`,
		now, now, id); err != nil {
		return fmt.Errorf("pipeline: soft delete schedules: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("pipeline: soft delete: %w", err)
	}
	return nil
}

// SetStatus flips a pipeline's governance status (active | proposed |
// disabled) by id. Used by the approve/enable (→active), reject (handled
// via SoftDelete), and disable (→disabled) governance endpoints. Returns
// ErrNotFound when no live row matches so callers can map to 404.
func (s *Store) SetStatus(ctx context.Context, id, status string) error {
	return s.setStatus(ctx, id, status, nil, "")
}

// SetReviewedStatus is SetStatus for the routine that was reviewed: one that
// changed since is ErrRoutineChanged.
func (s *Store) SetReviewedStatus(ctx context.Context, p *Pipeline, status string) error {
	return s.setStatus(ctx, p.ID, status, ReviewedAs(p), "")
}

// ActivateReviewed makes the routine userID reviewed live and records the
// approval of its version. One that changed since is ErrRoutineChanged.
func (s *Store) ActivateReviewed(ctx context.Context, p *Pipeline, userID string) error {
	return s.setStatus(ctx, p.ID, "active", ReviewedAs(p), userID)
}

func (s *Store) setStatus(ctx context.Context, id, status string, reviewed *ReviewedRoutine, approvedBy string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pipeline: begin set status: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if reviewed != nil {
		if err := reviewed.unchanged(ctx, tx, id); err != nil {
			return err
		}
	}
	now := tsformat.Format(s.now())
	res, err := tx.ExecContext(ctx,
		`UPDATE pipelines SET status = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		status, now, id)
	if err != nil {
		return fmt.Errorf("pipeline: set status: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if approvedBy != "" {
		if err := s.approveLiveTx(ctx, tx, id, approvedBy, decisionApproved); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("pipeline: commit set status: %w", err)
	}
	return nil
}

// SetMonthlyBudget sets (or clears, with 0) the routine's monthly spend
// cap (#1422 item 3). Independent of Save/versioning — this is
// out-of-band operator config, not part of the DSL, so it never bumps
// the routine's version history.
func (s *Store) SetMonthlyBudget(ctx context.Context, id string, amountUSD float64) error {
	if amountUSD < 0 {
		return fmt.Errorf("pipeline: monthly budget cannot be negative")
	}
	now := tsformat.Format(s.now())
	res, err := s.db.ExecContext(ctx,
		`UPDATE pipelines SET monthly_budget_usd = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		amountUSD, now, id)
	if err != nil {
		return fmt.Errorf("pipeline: set monthly budget: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordInvocation increments invocation_count and updates
// last_invoked_at + last_invocation_status. Called by the executor
// after a run completes (success or failure). Best-effort: if the
// row is soft-deleted mid-run, we silently no-op — the run already
// happened and journal_entries hold the truth.
func (s *Store) RecordInvocation(ctx context.Context, id string, status string) error {
	// #2294: fixed-width so COALESCE(last_invoked_at, created_at) DESC (List's
	// OrderByRecent, :455) compares like-for-like — see tsformat's own doc
	// comment for why the old trimmed-fraction format broke that sort.
	now := tsformat.Format(s.now())
	_, err := s.db.ExecContext(ctx, `
UPDATE pipelines
SET invocation_count = invocation_count + 1,
    last_invoked_at = ?,
    last_invocation_status = ?,
    updated_at = ?
WHERE id = ? AND deleted_at IS NULL`, now, status, now, id)
	if err != nil {
		return fmt.Errorf("pipeline: record invocation: %w", err)
	}
	return nil
}

// scanOne runs a SELECT-one query and decodes the result. Wrapped
// here so GetByID and GetBySlug share the row-decoding path.
func (s *Store) scanOne(ctx context.Context, q string, args ...any) (*Pipeline, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("pipeline: query: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		// A read that failed is not a routine that does not exist.
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("pipeline: read: %w", err)
		}
		return nil, ErrNotFound
	}
	p, err := scanPipeline(rows)
	if err != nil {
		return nil, fmt.Errorf("pipeline: scan: %w", err)
	}
	return p, nil
}

// findIDBySlug returns just the id + created_at for a workspace+slug
// pair. Cheap lookup used by the upsert path so we don't materialise
// the whole row twice.
//
// It intentionally does NOT filter on `deleted_at IS NULL`: the
// (workspace_id, slug) UNIQUE index counts soft-deleted rows, so a
// tombstone keeps the slug occupied at the index level. If the lookup
// skipped tombstones, the upsert would fall through to INSERT and trip
// the constraint with ErrSlugConflict — which made a slug un-recreatable
// after deletion and broke `seed --nuke` re-seeds (nuke soft-deletes
// every routine, so the next seed 409'd on every slug). Finding the
// tombstone routes Save down the UPDATE path instead, which clears
// deleted_at (resurrect) and appends a fresh version — making save an
// idempotent upsert-by-slug.
// findIDBySlug also reports wasDeleted so Save can tell a plain edit
// (row was live) from a resurrection (row was tombstoned) — the two
// cases update the row very differently.
func (s *Store) findIDBySlug(ctx context.Context, workspaceID, slug string) (id string, createdAt time.Time, wasDeleted bool, err error) {
	var (
		rawID        string
		rawCreatedAt string
		deletedAt    sql.NullString
	)
	err = s.db.QueryRowContext(ctx,
		`SELECT id, created_at, deleted_at FROM pipelines WHERE workspace_id = ? AND slug = ?`,
		workspaceID, slug,
	).Scan(&rawID, &rawCreatedAt, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, ErrNotFound
	}
	if err != nil {
		return "", time.Time{}, false, err
	}
	t, _ := time.Parse(time.RFC3339Nano, rawCreatedAt)
	return rawID, t, deletedAt.Valid, nil
}

// pipelineColumns is the canonical SELECT list. Keeping it as a const
// keeps every query aligned with the scanPipeline column ordering —
// any drift here surfaces as a clear panic in tests rather than silent
// off-by-one decoding.
const pipelineColumns = `
    id, workspace_id, slug, name, COALESCE(description, ''), dsl_version,
    definition_json, definition_hash,
    ephemeral, workspace_visible, invocation_count,
    last_invoked_at, COALESCE(last_invocation_status, ''),
    COALESCE(author_crew_id, ''), COALESCE(author_agent_id, ''),
    COALESCE(author_user_id, ''), COALESCE(author_chat_id, ''),
    COALESCE(author_run_id, ''),
    authored_via, COALESCE(imported_from_url, ''),
    last_test_run_at, last_test_run_passed,
    COALESCE(execution_tier_json, ''),
    COALESCE(status, 'active'),
    COALESCE(monthly_budget_usd, 0),
    COALESCE(icon, ''), COALESCE(color, ''),
    created_at, updated_at, deleted_at`

// rowScanner narrows the rows interface to just what we need so
// scanPipeline can be called from both *sql.Rows (List) and the
// single-row paths (GetByID/GetBySlug). Either of those returns a
// *sql.Rows that satisfies this interface.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanPipeline decodes one row in the order defined by pipelineColumns.
// Time fields are parsed via parseTimePtr — SQLite returns RFC3339Nano
// strings for our datetime('now','subsec') defaults, but tests can
// surprise us with bare RFC3339 too, so the helper accepts both.
func scanPipeline(rs rowScanner, extra ...any) (*Pipeline, error) {
	var (
		p                 Pipeline
		lastInvoked       sql.NullString
		lastTestRunAt     sql.NullString
		lastTestRunPassed int
		ephemeral, vis    int
		createdAt         string
		updatedAt         string
		deletedAt         sql.NullString
		authoredVia       string
	)
	dest := []any{
		&p.ID, &p.WorkspaceID, &p.Slug, &p.Name, &p.Description, &p.DSLVersion,
		&p.DefinitionJSON, &p.DefinitionHash,
		&ephemeral, &vis, &p.InvocationCount,
		&lastInvoked, &p.LastInvocationStatus,
		&p.AuthorCrewID, &p.AuthorAgentID,
		&p.AuthorUserID, &p.AuthorChatID,
		&p.AuthorRunID,
		&authoredVia, &p.ImportedFrom,
		&lastTestRunAt, &lastTestRunPassed,
		&p.ExecutionTierJSON,
		&p.Status,
		&p.MonthlyBudgetUSD,
		&p.Icon, &p.Color,
		&createdAt, &updatedAt, &deletedAt}
	err := rs.Scan(append(dest, extra...)...)
	if err != nil {
		return nil, err
	}
	p.Ephemeral = ephemeral != 0
	p.WorkspaceVisible = vis != 0
	p.LastTestRunPassed = lastTestRunPassed != 0
	p.AuthoredVia = AuthoredVia(authoredVia)
	p.LastInvokedAt = parseTimePtr(lastInvoked.String)
	p.LastTestRunAt = parseTimePtr(lastTestRunAt.String)
	p.CreatedAt = parseTimeOrZero(createdAt)
	p.UpdatedAt = parseTimeOrZero(updatedAt)
	if deletedAt.Valid {
		t := parseTimeOrZero(deletedAt.String)
		p.DeletedAt = &t
	}
	return &p, nil
}

// SetAppearance stores a routine's icon and colour.
//
// Deliberately its own statement rather than a field on SaveInput: Save
// rewrites definition_json, recomputes definition_hash and can mint a
// new version, and none of that should happen because somebody picked a
// different colour. This touches two columns and updated_at.
//
// Empty strings CLEAR the value — the UI falls back to deriving a stable
// icon from the slug when unset, so "back to default" has to be
// reachable. They are stored as NULL rather than ” so the column
// carries one meaning for "not set" instead of two.
func (s *Store) SetAppearance(ctx context.Context, workspaceID, slug, icon, color string) error {
	iconVal := sql.NullString{String: icon, Valid: icon != ""}
	colorVal := sql.NullString{String: color, Valid: color != ""}
	now := tsformat.Format(s.now())
	res, err := s.db.ExecContext(ctx,
		`UPDATE pipelines SET icon = ?, color = ?, updated_at = ?
         WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`,
		iconVal, colorVal, now, workspaceID, slug,
	)
	if err != nil {
		return fmt.Errorf("set appearance: %w", err)
	}
	// A workspace mismatch and a missing routine are the same zero rows
	// here, and both are ErrNotFound on purpose: telling one tenant that
	// another tenant's slug exists is a leak, however small.
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set appearance: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// definitionHash returns sha256 of the raw DSL JSON bytes as lowercase
// hex. Used for cheap dedup and for marketplace integrity checks. We
// hash the string as the caller passed it — re-marshalling would
// produce stable output but break integrity for documents that
// preserve significant whitespace or key ordering (some schemas do).
func definitionHash(definitionJSON string) string {
	return DefinitionHash([]byte(definitionJSON))
}

// DefinitionHash is the exported single-source-of-truth implementation
// of the routine definition hash. The HMAC save_token wiring in
// internal/api uses this to bind a token to a specific DSL version;
// historically internal/api had its own copy and the two were free
// to drift (different pre-processing, different encoding) which would
// silently break save_token verification. Keep one impl, share both
// callers.
func DefinitionHash(definitionJSON []byte) string {
	sum := sha256.Sum256(definitionJSON)
	return hex.EncodeToString(sum[:])
}

// generatePipelineID mints a new "pln_"-prefixed CUID. Format mirrors
// internal/api/cuid.generateCUID exactly so log lines and journal
// entries from agents and pipelines look consistent. The package-local
// copy avoids importing internal/api (which imports half the world).
//
// Layout: "pln_c" + base36(unix-millis) + 4-hex counter + 8-hex random.
func generatePipelineID() string {
	ts := time.Now().UnixMilli()
	c := pipelineCounter.Add(1)
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		b[0] = byte(c >> 24)
		b[1] = byte(c >> 16)
		b[2] = byte(ts >> 8)
		b[3] = byte(ts)
	}
	var buf [40]byte
	out := append(buf[:0], 'p', 'l', 'n', '_', 'c')
	out = strconv.AppendInt(out, ts, 36)
	tail := c % 65536
	const hexdigits = "0123456789abcdef"
	out = append(out,
		hexdigits[(tail>>12)&0xf],
		hexdigits[(tail>>8)&0xf],
		hexdigits[(tail>>4)&0xf],
		hexdigits[tail&0xf],
	)
	out = append(out, hex.EncodeToString(b)...)
	return string(out)
}

var pipelineCounter atomic.Uint64

// nullStr converts an empty Go string to an SQL NULL via sql.NullString
// so the column stores NULL (and the partial indexes behave as
// expected) rather than an empty-string row that would still match the
// index predicate. Non-empty strings round-trip unchanged.
func nullStr(s string) any {
	if s == "" {
		return sql.NullString{}
	}
	return s
}

// parseTimePtr returns a pointer to the parsed time, or nil if the
// input is empty / unparseable. Used for the nullable timestamp
// columns where "no value" carries semantic weight (last_invoked_at
// nil = "never invoked", not "invoked at zero time").
func parseTimePtr(s string) *time.Time {
	if s == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return &t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return &t
	}
	return nil
}

// parseTimeOrZero is the non-nullable cousin of parseTimePtr — used
// for columns we know have a NOT NULL DEFAULT (created_at, updated_at).
// On parse failure we return zero time rather than panicking; tests
// that care will assert on the zero check.
func parseTimeOrZero(s string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

// isUniqueViolation matches the SQLite error string for UNIQUE
// constraint failures across both modernc.org/sqlite and mattn's
// pure-Go alternative. Both surface the same "UNIQUE constraint
// failed:" prefix; we don't need to type-assert for finer detail.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "constraint failed: UNIQUE")
}

// sanitizeChangeSummary bounds and cleans the caller-supplied version note
// before it is persisted: control characters (ANSI/OSC escapes, CR/LF) are
// stripped so `routine versions` and the versions UI can render the value
// raw without terminal-injection risk, and length is capped at 500 runes so
// a multi-megabyte body can't balloon every versions listing. Empty after
// sanitization = NULL (handled by the caller).
func sanitizeChangeSummary(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	cleaned := make([]rune, 0, len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			cleaned = append(cleaned, ' ')
			continue
		}
		cleaned = append(cleaned, r)
	}
	if len(cleaned) > 500 {
		cleaned = append(cleaned[:499], '…')
	}
	return strings.TrimSpace(string(cleaned))
}
