package pipeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/inbox"
)

// A step is stopped when its values may not be passed on, also after a person
// approved it. The decision and its card stay what they are. Everybody who could
// decide, and the one who did, gets a message of their own that nothing came of
// it. It names neither the run nor its values: they may not read the run. The routine
// is kept by its id, and its name is added for a reader who may see routines.
const (
	NotSentSubkind   = "approved_not_sent"
	NotSentRoutine   = "routine_id"
	notSentAction    = "This action was approved but was not carried out."
	notSentAfterGate = "This step was not carried out."
	notSentBody      = "Crewship could not confirm that the values in this run may be passed on. If you still need it, start the routine yourself and enter the values again."
)

// stoppedApproval names the approval a stopped step had asked for itself.
type stoppedApproval struct {
	stepKey string
	// asker: only the one who asked for the run could decide.
	asker bool
	error
}

func (s stoppedApproval) Unwrap() error { return s.error }

// ofApproval adds the approval of the step itself, unless a later one stopped it.
func ofApproval(stepKey string, err error) error {
	var other stoppedApproval
	if !unreportedStop(err) || errors.As(err, &other) {
		return err
	}
	return stoppedApproval{stepKey: stepKey, error: err}
}

// reportedStop is a stopped step whose people have been told.
type reportedStop struct{ error }

func (r reportedStop) Unwrap() error { return r.error }

// unreportedStop reports whether the error is a stopped step nobody was told of,
// which the step that called the routine may have asked about.
func unreportedStop(err error) bool {
	var told reportedStop
	return errors.Is(err, errClosedEvent) && !errors.As(err, &told)
}

// stoppedCall is the failure of a called routine or of a repeated step that was
// stopped. Its text says so already.
type stoppedCall struct{ error }

func (stoppedCall) Is(target error) bool { return target == errClosedEvent }

func nestedFailure(step Step, nested *RunResult) error {
	err := fmt.Errorf("nested pipeline %q failed at step %q: %s", step.PipelineSlug, nested.FailedAtStep, nested.ErrorMessage)
	if nested.refusedCall != nil {
		err = refusedCallError{err, nested.refusedCall}
	}
	if nested.unreportedStop {
		return stoppedCall{err}
	}
	return err
}

// noticeRetry are the waits between attempts to write the messages.
var noticeRetry = []time.Duration{100 * time.Millisecond, time.Second}

// notices is shared by a run and the routines it calls.
type notices struct {
	// run is the stored one. A called routine has an id that is not stored.
	run string
	// untold keeps the run open when somebody could not be told.
	untold atomic.Bool
}

// reportNotSent tells the people behind the approval of a stopped step, or those
// who look after routines when nobody was asked. A run whose messages could not be
// written does not end: it is picked up again, stops at the same step and writes
// them then.
func (e *Executor) reportNotSent(ctx context.Context, step Step, in RunInput, runID string, depth int, stopped error) error {
	if !unreportedStop(stopped) || e.runStore == nil || in.notices == nil {
		return stopped
	}
	ctx = context.WithoutCancel(ctx)
	told, err := e.writeNotSent(ctx, step, in, runID, depth, stopped)
	for _, wait := range noticeRetry {
		if err == nil {
			break
		}
		time.Sleep(wait)
		told, err = e.writeNotSent(ctx, step, in, runID, depth, stopped)
	}
	if err != nil {
		slog.Default().Error("people were not told that a step was stopped, the run stays open", "run", in.notices.run, "step", step.ID, "error", err)
		in.notices.untold.Store(true)
		return stopped
	}
	if !told {
		return stopped
	}
	return reportedStop{stopped}
}

func (e *Executor) writeNotSent(ctx context.Context, step Step, in RunInput, runID string, depth int, stopped error) (told bool, err error) {
	db := e.runStore.db
	var routine, day string
	err = db.QueryRowContext(ctx, `SELECT COALESCE(pipeline_id,''),substr(started_at,1,10) FROM pipeline_runs WHERE id=? AND workspace_id=?`, in.notices.run, in.WorkspaceID).Scan(&routine, &day)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // A trial of a draft. Its result is read right away.
	}
	if err != nil {
		return false, err
	}
	title, roles := notSentAction, []string{"OWNER", "ADMIN"}
	var own stoppedApproval
	var tokens []string
	if errors.As(stopped, &own) {
		if own.asker {
			roles = nil
		}
		if tokens, err = approvedTokens(ctx, db, in.WorkspaceID, []string{runID, in.notices.run}, []string{own.stepKey}); err != nil {
			return false, err
		}
	}
	if len(tokens) == 0 {
		title, roles = notSentAfterGate, []string{"OWNER", "ADMIN", "MANAGER"}
		if tokens, err = approvedTokens(ctx, db, in.WorkspaceID, []string{runID}, gatesBefore(in.dsl, step.ID)); err != nil {
			return false, err
		}
	}
	about := []string{}
	for _, token := range tokens {
		about = append(about, token+"\x00"+executionIn(ctx).path+"\x00"+step.ID)
	}
	if len(tokens) == 0 {
		if depth > 0 {
			return false, nil // The step that called this one may have been asked about.
		}
		// Nobody was asked. An automation may stop many times, so once a day.
		tokens, about = []string{""}, []string{routine + "\x00" + step.ID + "\x00" + day}
	}
	for i, token := range tokens {
		people, err := deciders(ctx, db, in.WorkspaceID, token, roles)
		if err != nil {
			return false, err
		}
		for _, person := range people {
			id := sha256.Sum256([]byte(about[i] + "\x00" + person))
			if err := inbox.Insert(ctx, db, slog.Default(), inbox.Item{
				WorkspaceID: in.WorkspaceID, Kind: inbox.KindMessage, SourceID: NotSentSubkind + "_" + hex.EncodeToString(id[:]),
				TargetUserID: person, Title: title, BodyMD: notSentBody, SenderType: "system", SenderName: "Routines", Priority: "high",
				Payload: map[string]any{"subkind": NotSentSubkind, NotSentRoutine: routine},
			}); err != nil {
				return false, err
			}
			told = true
		}
	}
	return told, nil
}

// approvedTokens are the approvals given in these runs for these steps.
func approvedTokens(ctx context.Context, db *sql.DB, workspaceID string, runs, steps []string) ([]string, error) {
	if len(steps) == 0 {
		return nil, nil
	}
	rawRuns, err := json.Marshal(runs)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}
	return texts(ctx, db, `SELECT token FROM pipeline_waitpoints WHERE workspace_id=? AND pipeline_run_id IN (SELECT value FROM json_each(?)) AND kind='approval' AND status='approved' AND step_id IN (SELECT value FROM json_each(?))`, workspaceID, string(rawRuns), string(raw))
}

// deciders are the members who could decide about the approval and the one who
// did, as long as they are in the workspace.
func deciders(ctx context.Context, db *sql.DB, workspaceID, token string, roles []string) ([]string, error) {
	raw, err := json.Marshal(append([]string{}, roles...))
	if err != nil {
		return nil, err
	}
	return texts(ctx, db, `SELECT m.user_id FROM workspace_members m JOIN users u ON u.id=m.user_id AND u.suspended_at IS NULL
 WHERE m.workspace_id=? AND (m.access_mode='trusted' AND m.role IN (SELECT value FROM json_each(?))
  OR m.user_id=(SELECT decided_by_user_id FROM pipeline_waitpoints WHERE token=? AND workspace_id=m.workspace_id))`, workspaceID, string(raw), token)
}

func texts(ctx context.Context, db *sql.DB, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		found = append(found, text)
	}
	return found, rows.Err()
}

// gatesBefore are the approval steps this step waited for: the closest one before
// it, or the closest on each branch when the routine says what depends on what.
func gatesBefore(dsl *DSL, id string) []string {
	if dsl == nil {
		return nil
	}
	gate := func(s *Step) bool { return s.Type == StepWait }
	if !hasNeeds(dsl) {
		last := ""
		for i := range dsl.Steps {
			if dsl.Steps[i].ID == id {
				if last == "" {
					return nil
				}
				return []string{last}
			}
			if gate(&dsl.Steps[i]) {
				last = dsl.Steps[i].ID
			}
		}
		return nil
	}
	byID := map[string]*Step{}
	for i := range dsl.Steps {
		byID[dsl.Steps[i].ID] = &dsl.Steps[i]
	}
	var found []string
	seen, next := map[string]bool{id: true}, []string{id}
	for len(next) > 0 {
		step := byID[next[0]]
		next = next[1:]
		if step == nil {
			continue
		}
		for _, need := range step.Needs {
			if seen[need] {
				continue
			}
			seen[need] = true
			if before := byID[need]; before != nil && gate(before) {
				found = append(found, need)
				continue
			}
			next = append(next, need)
		}
	}
	return found
}

// What a card says before the decision. The answer is worked out when the card is
// read, so it also covers cards an earlier version wrote.
const (
	warnStepWillNotRun = "If you approve this, this step will not be carried out: "
	warnStepMayNotRun  = "Approving this may have no effect. A later step that would pass on values of this run will not be carried out: "
	warnUnknownStart   = "it is not known what started this run."
	warnChatText       = "the text of this run comes from a chat, and nobody who may share it asked for the run."
	warnClosedEvent    = "an event that not everybody may read started this run."
)

// ApprovalWarning says what an open approval would not do, and is empty when
// nothing stands in its way.
func ApprovalWarning(ctx context.Context, db *sql.DB, workspaceID, token string) (string, error) {
	warnings, err := ApprovalWarnings(ctx, db, workspaceID, []string{token})
	return warnings[token], err
}

// ApprovalWarnings looks up all pending cards on a page in a bounded number of queries.
func ApprovalWarnings(ctx context.Context, db *sql.DB, workspaceID string, tokens []string) (map[string]string, error) {
	raw, err := json.Marshal(tokens)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT w.token,w.pipeline_run_id,w.step_id,COALESCE((SELECT v.definition_json FROM pipeline_versions v WHERE v.pipeline_id=r.pipeline_id AND v.version=r.pipeline_version),(SELECT p.definition_json FROM pipelines p WHERE p.id=r.pipeline_id),'')
 FROM pipeline_waitpoints w JOIN pipeline_runs r ON r.id=w.pipeline_run_id AND r.workspace_id=w.workspace_id
 WHERE w.token IN (SELECT value FROM json_each(?)) AND w.workspace_id=? AND w.status='pending' AND w.kind='approval'`, string(raw), workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type card struct{ token, run, step, definition string }
	var cards []card
	var runs []string
	for rows.Next() {
		var c card
		if err := rows.Scan(&c.token, &c.run, &c.step, &c.definition); err != nil {
			return nil, err
		}
		cards = append(cards, c)
		runs = append(runs, c.run)
	}
	if err := rows.Err(); err != nil || len(cards) == 0 {
		return nil, err
	}
	sources, err := chataudience.ApprovalSources(ctx, db, workspaceID, runs)
	if err != nil {
		return nil, err
	}
	warnings := map[string]string{}
	for _, c := range cards {
		source, ok := sources[c.run]
		if !ok {
			return nil, sql.ErrNoRows
		}
		warnings[c.token] = approvalWarning(c.step, c.definition, source)
	}
	return warnings, nil
}

func approvalWarning(stepID, definition string, source chataudience.ApprovalSource) string {
	closed := source.Closed
	why := warnUnknownStart
	if closed {
		if source.Known {
			why = warnClosedEvent
		}
	} else {
		if !source.BlockedChat || IsSendApprovalStepKey(stepID) {
			return ""
		}
		why = warnChatText
	}
	if !IsCrewshipApprovalStepKey(stepID) {
		return warnStepMayNotRun + why
	}
	var dsl DSL
	if json.Unmarshal([]byte(definition), &dsl) == nil {
		if step := findStep(&dsl, crewshipApprovalStep(stepID)); step != nil {
			event := &closedEvent{}
			if closed {
				event = event.in(&dsl)
			}
			if event.refuseAction(*step) == nil {
				return ""
			}
			return warnStepWillNotRun + why
		}
	}
	return warnStepMayNotRun + why
}
