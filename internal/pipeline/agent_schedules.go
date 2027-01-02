package pipeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ScheduleAgent marks a schedule write as an agent's. Crew is the crew the
// server knows the agent by, never one it only claims. An agent without a crew
// has "" and plans only routines without one. Caller is the crew it works
// in, when it builds a routine for another one.
type ScheduleAgent struct {
	Crew, Caller string
	// Pinned is set by a save that left the routine's schedules with the version
	// they ran before.
	Pinned *PinnedSchedules
}

// PinnedSchedules says how many schedules stayed with which version.
type PinnedSchedules struct{ Schedules, Version int }

// Reasons an agent's write leaves the schedules as they are.
const (
	ScheduleKeptPerson    = "changed_by_person"
	ScheduleKeptOff       = "switched_off"
	ScheduleKeptOtherCrew = "other_crew"
	ScheduleKeptStrict    = "needs_person"
	ScheduleKeptDeleted   = "deleted_by_person"
)

// ScheduleKept is the answer to an agent whose schedule write changed nothing.
type ScheduleKept struct{ Reason string }

func (k *ScheduleKept) Error() string {
	switch k.Reason {
	case ScheduleKeptPerson:
		return "The schedule was not changed: a person made or changed it, or nobody is known to have made it. Ask them to change it."
	case ScheduleKeptOff:
		return "The schedule was not changed: this routine has a schedule that is switched off or waits for approval, and only a person can switch it on."
	case ScheduleKeptDeleted:
		return "The schedule was not changed: a person deleted a schedule of this routine, and only a person can plan the routine again."
	case ScheduleKeptOtherCrew:
		return "The schedule was not changed: an agent plans only the routines of its own crew, also as the check before a start."
	}
	return "The schedule was not changed: in a strict crew only a person changes a schedule that is on or starts a routine at a set time."
}

// checkAgentCrew refuses a routine that is not the agent's crew's. An empty id
// names no routine.
func checkAgentCrew(ctx context.Context, x sqlExecQuerier, agent *ScheduleAgent, workspaceID string, routines ...string) error {
	for _, id := range routines {
		if id == "" {
			continue
		}
		var crew string
		err := x.QueryRowContext(ctx, `SELECT COALESCE(author_crew_id, '') FROM pipelines WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`, id, workspaceID).Scan(&crew)
		if errors.Is(err, sql.ErrNoRows) || err == nil && crew != agent.Crew {
			return &ScheduleKept{ScheduleKeptOtherCrew}
		}
		if err != nil {
			return fmt.Errorf("check the crew of a planned routine: %w", err)
		}
	}
	return nil
}

// changedByPerson stands in creator_setup_sha256 of a schedule an agent made and
// a person edited since. It stays when the person puts the old value back, and
// the schedule remains the agent's: nobody vouches for what it runs.
const changedByPerson = "person"

// markPersonsEdit records a person's edit that leaves the agent the creator.
func markPersonsEdit(ctx context.Context, x sqlExecQuerier, id string) error {
	if _, err := x.ExecContext(ctx, `UPDATE pipeline_schedules SET creator_setup_sha256 = ? WHERE id = ? AND creator_kind = ?`, changedByPerson, id, ScheduleCreatorAgent); err != nil {
		return fmt.Errorf("record who edited the schedule: %w", err)
	}
	return nil
}

// checkNotDeleted refuses an agent's schedule for a routine whose schedule was
// deleted, until a person plans the routine again. Only people delete schedules
// this way, and the deleted rows are kept. It counts only a person's schedule
// that is still there and was surely made after the last deletion; a time that
// cannot be read or compared keeps the refusal.
func checkNotDeleted(ctx context.Context, x sqlExecQuerier, workspaceID, routine string) error {
	rows, err := x.QueryContext(ctx, `SELECT deleted_at, COALESCE(created_at, ''), COALESCE(creator_kind, '') FROM pipeline_schedules WHERE workspace_id = ? AND target_pipeline_id = ?`, workspaceID, routine)
	if err != nil {
		return fmt.Errorf("check deleted schedules: %w", err)
	}
	defer rows.Close()
	var deleted, planned time.Time
	unclear := false
	for rows.Next() {
		var gone sql.NullString
		var made, kind string
		if err := rows.Scan(&gone, &made, &kind); err != nil {
			return fmt.Errorf("check deleted schedules: %w", err)
		}
		if gone.Valid {
			_, until, ok := storedMoment(gone.String)
			unclear = unclear || !ok
			if until.After(deleted) {
				deleted = until
			}
		} else if from, _, ok := storedMoment(made); ok && kind == ScheduleCreatorHuman && from.After(planned) {
			planned = from
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("check deleted schedules: %w", err)
	}
	if unclear || !deleted.IsZero() && !planned.After(deleted) {
		return &ScheduleKept{ScheduleKeptDeleted}
	}
	return nil
}

// storedMoment reads a time as Go writes it or as SQLite's datetime() does, and
// returns the first and the last instant the text can mean.
func storedMoment(s string) (from, until time.Time, ok bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999"} { // tsformat:allow: read-only parse, not a SQL comparison
		from, err := time.Parse(layout, s)
		if err != nil {
			continue
		}
		unit := time.Second
		if _, fraction, found := strings.Cut(s, "."); found {
			for _, c := range fraction {
				if c < '0' || c > '9' {
					break
				}
				unit /= 10
			}
		}
		return from.UTC(), from.UTC().Add(max(unit, 1) - 1), true
	}
	return time.Time{}, time.Time{}, false
}

// checkAgentAdds refuses another schedule for a routine that has one switched
// off, which would start what a person stopped.
func checkAgentAdds(ctx context.Context, x sqlExecQuerier, in SaveScheduleInput) error {
	if err := checkAgentCrew(ctx, x, in.Agent, in.WorkspaceID, in.TargetPipelineID, in.WakePipelineID); err != nil {
		return err
	}
	if err := checkNotDeleted(ctx, x, in.WorkspaceID, in.TargetPipelineID); err != nil {
		return err
	}
	// Asked again here: the crew may have become strict since the request came.
	if strict, err := in.Agent.strict(ctx, x); err != nil {
		return err
	} else if strict {
		return &ScheduleKept{ScheduleKeptStrict}
	}
	var off bool
	if err := x.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pipeline_schedules WHERE workspace_id = ? AND target_pipeline_id = ? AND deleted_at IS NULL AND enabled = 0)`,
		in.WorkspaceID, in.TargetPipelineID).Scan(&off); err != nil {
		return fmt.Errorf("check schedules that are switched off: %w", err)
	}
	if off {
		return &ScheduleKept{ScheduleKeptOff}
	}
	return nil
}

// checkAgentChanges refuses a change of an existing schedule unless it is as an
// agent left it.
func checkAgentChanges(ctx context.Context, x sqlExecQuerier, in SaveScheduleInput, id string) error {
	var creator, saved, wake, activation string
	var enabled bool
	if err := x.QueryRowContext(ctx, `SELECT COALESCE(creator_kind, ''), COALESCE(creator_setup_sha256, ''), COALESCE(wake_pipeline_id, ''), COALESCE(activation, ''), enabled
		FROM pipeline_schedules WHERE id = ?`, id).Scan(&creator, &saved, &wake, &activation, &enabled); err != nil {
		return fmt.Errorf("check who changed the schedule: %w", err)
	}
	if !enabled && activation != TriggerActivationDraft {
		return &ScheduleKept{ScheduleKeptOff}
	}
	if creator != ScheduleCreatorAgent {
		return &ScheduleKept{ScheduleKeptPerson}
	}
	// A schedule from before agents recorded this has nothing to compare. An edit
	// since then left changedByPerson.
	if saved != "" {
		now, err := agentScheduleSetup(ctx, x, id)
		if err != nil {
			return err
		}
		if now != saved {
			return &ScheduleKept{ScheduleKeptPerson}
		}
	}
	return checkAgentCrew(ctx, x, in.Agent, in.WorkspaceID, in.TargetPipelineID, wake)
}

// agentScheduleSetup is what a person can change without becoming the
// schedule's creator, as it is now. It is stored in creator_setup_sha256, which
// says something else for a schedule of a person.
func agentScheduleSetup(ctx context.Context, x sqlExecQuerier, id string) (string, error) {
	var name, catchup string
	var spread, failures int
	if err := x.QueryRowContext(ctx, `SELECT name, COALESCE(catchup_policy, ''), COALESCE(spread_seconds, 0), COALESCE(max_consecutive_failures, 0) FROM pipeline_schedules WHERE id = ?`, id).
		Scan(&name, &catchup, &spread, &failures); err != nil {
		return "", fmt.Errorf("read an agent's schedule: %w", err)
	}
	line, err := json.Marshal([]any{name, catchup, spread, failures})
	if err != nil {
		return "", err
	}
	return "agent:" + strings.ToLower(fmt.Sprintf("%x", sha256.Sum256(line))), nil
}

// strict says whether the agent's crew, or the one it builds for, lets nothing
// start before a person agrees.
func (a *ScheduleAgent) strict(ctx context.Context, x sqlExecQuerier) (bool, error) {
	var strict bool
	if err := x.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crews WHERE id IN (?, ?) AND autonomy_level = 'strict')`, a.Crew, a.Caller).Scan(&strict); err != nil {
		return false, fmt.Errorf("check the crew's autonomy: %w", err)
	}
	return strict, nil
}

// sameTrigger says whether a save with a trigger asks for the schedule there is.
func sameTrigger(ctx context.Context, x sqlExecQuerier, id string, p preparedSchedule) (bool, error) {
	var same bool
	if err := x.QueryRowContext(ctx, `SELECT name = ? AND cron_expr = ? AND timezone = ? AND json(inputs_json) = json(?) AND catchup_policy = ? AND COALESCE(?, max_consecutive_failures) = max_consecutive_failures
		FROM pipeline_schedules WHERE id = ?`, p.in.Name, p.in.CronExpr, p.in.Timezone, string(p.inputsJSON), p.in.CatchupPolicy, nullIntIfPositive(p.in.MaxConsecutiveFailures), id).Scan(&same); err != nil {
		return false, fmt.Errorf("compare the schedule: %w", err)
	}
	return same, nil
}

// ErrRoutinePlanned refuses an agent's change of a routine that a schedule or a
// queued run in a strict crew uses in a way that cannot be kept at its present
// version.
var ErrRoutinePlanned = errors.New("a schedule or a queued run in a strict crew uses this routine, so only a person can change it")

// keepPlannedVersion keeps what the schedules of strict crews run, and what
// waits in the queue there, whatever started it, before an agent saves the routine under slug. id is "" for a new one and deleted says
// that the save would bring a deleted one back.
//
// The crew of the scheduled routine decides, whoever saves. A schedule is
// pinned to the version of its routine. It cannot name the version of its wake
// routine or of a routine that either of them calls, so those are refused. A
// draft is left alone: whoever activates it agrees to what is there then.
//
// The crew and the agent a routine acts for, and its publication authority, are
// the routine's and not a version's. A pin does not keep them, so a save that
// would change them is refused even when the text stays.
func (a *ScheduleAgent) keepPlannedVersion(ctx context.Context, x sqlExecQuerier, in SaveInput, id string, deleted bool, newHash string) error {
	workspaceID, slug := in.WorkspaceID, in.Slug
	acts := deleted
	if id != "" && !deleted {
		var same bool
		if err := x.QueryRowContext(ctx, `SELECT definition_hash = ?1,
			COALESCE(author_crew_id, '') <> ?3 OR publication_authority_fingerprint IS NOT 'legacy-trusted:v1' OR COALESCE(author_agent_id, '') <>
			COALESCE(NULLIF(?2, ''), CASE WHEN ?3 = '' OR EXISTS(SELECT 1 FROM agents WHERE id = pipelines.author_agent_id AND crew_id = ?3) THEN author_agent_id END, '')
			FROM pipelines WHERE id = ?4`, newHash, in.Author.AgentID, in.Author.CrewID, id).Scan(&same, &acts); err != nil {
			return fmt.Errorf("compare the routine: %w", err)
		}
		if same && !acts {
			return nil
		}
	}
	strict, err := a.strict(ctx, x)
	if err != nil {
		return err
	}
	// The agent's own strict crew counts too, for a routine it builds for another.
	const planned = `s.workspace_id = ?1 AND s.deleted_at IS NULL AND s.activation IS NULL AND
		(EXISTS(SELECT 1 FROM crews c WHERE c.id = p.author_crew_id AND c.autonomy_level = 'strict') OR ?3 AND ?2 IN (s.target_pipeline_id, s.wake_pipeline_id))`
	// An accepted start belongs to its original routine even if the person who
	// made its trigger has since pinned, retargeted or deleted it.
	// A start that recovery gave up on never runs, so it does not wait.
	// Use this same predicate when freezing the waiting occurrences below.
	const waiting = `r.workspace_id = ?1
		AND (r.status = 'pending' OR (r.status = 'fired' AND COALESCE(r.fired_run_id, '') = '' AND COALESCE(r.reason_code, '') <> 'recovery_unknown'))
		AND (?3 AND r.pipeline_id = ?2 OR EXISTS (
			SELECT 1 FROM pipelines target JOIN crews c ON c.id = target.author_crew_id
			WHERE target.id = r.pipeline_id AND target.workspace_id = ?1 AND c.autonomy_level = 'strict'))`
	rows, err := x.QueryContext(ctx, `SELECT 0, s.target_pipeline_id, COALESCE(s.wake_pipeline_id, ''), s.target_pipeline_version IS NOT NULL, v.id IS NOT NULL,
		COALESCE(CASE WHEN s.target_pipeline_version IS NULL THEN p.definition_json ELSE v.definition_json END, ''), COALESCE(w.definition_json, '')
		FROM pipeline_schedules s JOIN pipelines p ON p.id = s.target_pipeline_id
		LEFT JOIN pipeline_versions v ON v.pipeline_id = p.id AND v.version = s.target_pipeline_version
		LEFT JOIN pipelines w ON w.id = s.wake_pipeline_id AND w.deleted_at IS NULL
		WHERE `+planned+`
		UNION ALL
		SELECT 1, r.pipeline_id, '', r.pinned_version IS NOT NULL, v.id IS NOT NULL,
			COALESCE(CASE WHEN r.pinned_version IS NULL THEN p.definition_json ELSE v.definition_json END, ''), ''
		FROM pending_runs r JOIN pipelines p ON p.id = r.pipeline_id AND p.workspace_id = r.workspace_id
		LEFT JOIN pipeline_versions v ON v.pipeline_id = p.id AND v.version = r.pinned_version
		WHERE `+waiting, workspaceID, id, strict)
	if err != nil {
		return fmt.Errorf("read what schedules run: %w", err)
	}
	defer rows.Close()
	var definitions []string
	follow := 0
	var waitingForHead bool
	for rows.Next() {
		var target, wake, definition, wakeDefinition string
		var queued, pinned, archived bool
		if err := rows.Scan(&queued, &target, &wake, &pinned, &archived, &definition, &wakeDefinition); err != nil {
			return fmt.Errorf("read what schedules run: %w", err)
		}
		if id != "" && wake == id {
			return ErrRoutinePlanned
		}
		if id != "" && target == id {
			if acts || pinned && !archived { // The save could become the missing version.
				return ErrRoutinePlanned
			}
			if !pinned && queued {
				waitingForHead = true
			} else if !pinned {
				follow++
			}
		}
		definitions = append(definitions, definition, wakeDefinition)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read what schedules run: %w", err)
	}
	rows.Close()
	called, err := routinesCalled(ctx, x, workspaceID, definitions...)
	if err != nil {
		return err
	}
	if _, runs := called[slug]; runs {
		return ErrRoutinePlanned
	}
	if follow == 0 && !waitingForHead {
		return nil
	}
	var version sql.NullInt64
	if err := x.QueryRowContext(ctx, `SELECT MAX(v.version) FROM pipelines p JOIN pipeline_versions v ON v.pipeline_id = p.id AND v.definition_hash = p.definition_hash
		AND v.authority_fingerprint = p.publication_authority_fingerprint WHERE p.id = ?`, id).Scan(&version); err != nil {
		return fmt.Errorf("read the version the schedules run: %w", err)
	}
	if !version.Valid {
		return ErrRoutinePlanned
	}
	if waitingForHead {
		if _, err := x.ExecContext(ctx, `UPDATE pending_runs AS r SET pinned_version = ?4
			WHERE r.pipeline_id = ?2 AND r.pinned_version IS NULL AND `+waiting,
			workspaceID, id, strict, version.Int64); err != nil {
			return fmt.Errorf("keep the version of waiting starts: %w", err)
		}
	}
	if follow == 0 {
		return nil
	}
	const following = `SELECT s.id FROM pipeline_schedules s JOIN pipelines p ON p.id = s.target_pipeline_id
		WHERE s.target_pipeline_id = ?2 AND s.target_pipeline_version IS NULL AND ` + planned
	if _, err := x.ExecContext(ctx, `UPDATE pipeline_schedules SET target_pipeline_version = ?4 WHERE id IN (`+following+`)`,
		workspaceID, id, strict, version.Int64); err != nil {
		return fmt.Errorf("keep the version the schedules run: %w", err)
	}
	a.Pinned = &PinnedSchedules{Schedules: follow, Version: int(version.Int64)}
	return nil
}

// routinesCalled is every routine the definitions call, also through other
// routines, in loops and in hooks: its slug and what identifies the version a
// call runs now, "" when there is no such routine. A definition that cannot be
// read cannot start either, so it calls nothing.
func routinesCalled(ctx context.Context, x sqlExecQuerier, workspaceID string, definitions ...string) (map[string]string, error) {
	called := map[string]string{}
	for len(definitions) > 0 {
		definition := definitions[0]
		definitions = definitions[1:]
		var routine calledRoutine
		if json.Unmarshal([]byte(definition), &routine) != nil {
			continue
		}
		for _, slug := range routine.calls() {
			if _, seen := called[slug]; seen {
				continue
			}
			var line, next string
			err := x.QueryRowContext(ctx, `SELECT json_array(p.id, p.author_crew_id, p.author_agent_id, p.head_version, p.definition_hash, quote(p.publication_authority_fingerprint), quote(v.authority_fingerprint), quote(v.publication_authority_json)),
				p.definition_json FROM pipelines p LEFT JOIN pipeline_versions v ON v.pipeline_id = p.id AND v.version = p.head_version
				WHERE p.workspace_id = ? AND p.slug = ? AND p.deleted_at IS NULL`, workspaceID, slug).Scan(&line, &next)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("read a called routine: %w", err)
			}
			called[slug] = line
			definitions = append(definitions, next)
		}
	}
	return called, nil
}

// ErrDraftChanged refuses the activation of a draft that is no longer what the
// person saw.
var ErrDraftChanged = errors.New("the schedule or its routine changed since you opened it; look at it again")

// draftRevision names what an activation would switch on: the schedule, the
// versions of the routines it starts and calls, who acts and what each may do. It also
// returns the version of the target.
func draftRevision(ctx context.Context, x sqlExecQuerier, id string) (revision string, version int, err error) {
	var line, workspaceID, definition, wake string
	if err := x.QueryRowContext(ctx, `SELECT json_array(s.id, s.name, s.target_pipeline_id, s.target_pipeline_version, s.cron_expr, s.timezone, s.inputs_json,
			s.wake_pipeline_id, s.wake_inputs_json, s.wake_fail_closed, s.catchup_policy, s.spread_seconds, s.max_consecutive_failures,
			COALESCE(s.target_pipeline_version, p.head_version), COALESCE(v.definition_hash, p.definition_hash), p.author_crew_id, p.author_agent_id,
			quote(CASE WHEN s.target_pipeline_version IS NULL THEN p.publication_authority_fingerprint END), quote(a.authority_fingerprint), quote(a.publication_authority_json),
			w.head_version, w.definition_hash, w.author_crew_id, w.author_agent_id, w.deleted_at, quote(w.publication_authority_fingerprint), quote(b.authority_fingerprint), quote(b.publication_authority_json)),
		COALESCE(s.target_pipeline_version, p.head_version, 0), s.workspace_id,
		COALESCE(CASE WHEN s.target_pipeline_version IS NULL THEN p.definition_json ELSE v.definition_json END, ''), COALESCE(w.definition_json, '')
		FROM pipeline_schedules s JOIN pipelines p ON p.id = s.target_pipeline_id
		LEFT JOIN pipeline_versions v ON v.pipeline_id = p.id AND v.version = s.target_pipeline_version
		LEFT JOIN pipeline_versions a ON a.pipeline_id = p.id AND a.version = COALESCE(s.target_pipeline_version, p.head_version)
		LEFT JOIN pipelines w ON w.id = s.wake_pipeline_id
		LEFT JOIN pipeline_versions b ON b.pipeline_id = w.id AND b.version = w.head_version
		WHERE s.id = ? AND s.deleted_at IS NULL`, id).Scan(&line, &version, &workspaceID, &definition, &wake); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, ErrNotFound
		}
		return "", 0, fmt.Errorf("read the schedule that waits: %w", err)
	}
	called, err := routinesCalled(ctx, x, workspaceID, definition, wake)
	if err != nil {
		return "", 0, err
	}
	revision, err = setupDigest([]any{line, called}) // map keys are sorted
	return revision, version, err
}

// DraftReview is a schedule that waits for a person, with what they agree to.
type DraftReview struct {
	Schedule *Schedule
	Revision string
	Version  int
}

// ReviewDraft reads a waiting schedule and its revision at one moment.
func (s *ScheduleStore) ReviewDraft(ctx context.Context, id string) (*DraftReview, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("review draft: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	out := &DraftReview{}
	if out.Schedule, err = getScheduleByID(ctx, tx, id); err != nil {
		return nil, err
	}
	if out.Schedule.Activation != TriggerActivationDraft {
		return nil, ErrScheduleNotDraft
	}
	out.Revision, out.Version, err = draftRevision(ctx, tx, id)
	return out, err
}
