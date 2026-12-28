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
	"unicode/utf8"
)

// runCrewshipStep dispatches one `crewship` verb through the CrewshipActions
// seam. The step's output is the internal route's JSON response, so a later
// step can transform it (`.identifier`) and act on what was created.
//
// Dry-run does not dispatch. A `crewship` step is a WRITE against real rows —
// an issue, an assignment, an escalation — and a preview that creates them is
// not a preview. It reports what it would have done instead, matching how
// dry_run treats every other side-effecting kind.
func (e *Executor) runCrewshipStep(ctx context.Context, step Step, render RenderContext, in RunInput, runID string, depth int) (string, float64, int64, error) {
	stepStart := time.Now()

	// Save-time validation rejects both of these; this is the belt for a
	// definition that reached the executor another way (a hand-edited row, a
	// draft run, an older build's saved DSL).
	if err := ValidateCrewshipAction(step.ID, step.Action); err != nil {
		return "", 0, 0, err
	}
	if err := ValidateCrewshipArgs(step.ID, step.Action, step.Args); err != nil {
		return "", 0, 0, err
	}

	args := renderCrewshipArgs(step.Args, render)

	if in.Mode == ModeDryRun {
		return fmt.Sprintf("<dry-run: would call %s>", step.Action), 0,
			time.Since(stepStart).Milliseconds(), nil
	}
	// Page payloads are JSON objects, not text. Preserve a whole-object template
	// from a collector without changing string interpolation for other verbs.
	if step.Action == "page.write" {
		if raw, ok := step.Args["data"].(string); ok {
			source := strings.TrimSpace(raw)
			match := templateRE.FindStringIndex(source)
			if match != nil && match[0] == 0 && match[1] == len(source) {
				rendered, _ := args["data"].(string)
				var object map[string]any
				if err := json.Unmarshal([]byte(rendered), &object); err != nil || object == nil {
					return "", 0, time.Since(stepStart).Milliseconds(), fmt.Errorf("crewship step %q: page.write data template must resolve to a JSON object", step.ID)
				}
				args["data"] = object
			}
		}
	}

	if err := in.closedEvent.refuseAction(step); err != nil {
		key := CrewshipApprovalStepKey(step.ID, CrewshipApprovalBinding(routineOperationKey(ctx, runID, step.ID), step.Action, args))
		return "", 0, 0, stoppedApproval{stepKey: key, error: err}
	}

	if e.crewship == nil {
		return "", 0, 0, fmt.Errorf("crewship step %q: no CrewshipActions wired on this executor "+
			"(production wiring is ExecutorDeps.Crewship in cmd_start.go)", step.ID)
	}

	// Asked again before every call: another decision may take days.
	agree := func() error { return nil }
	if in.chatText != nil && carriesRunValues(templatesIn(step.Args, nil)...) {
		sent, err := json.MarshalIndent(args, "", "  ")
		if err != nil {
			return "", 0, 0, fmt.Errorf("crewship step %q: %w", step.ID, err)
		}
		agree = func() error {
			return e.agreeToSend(ctx, step, in, runID, depth, sending{
				where: "Crewship, " + step.Action, readers: "Everybody in this workspace.", text: string(sent),
			})
		}
		if err := agree(); err != nil {
			// The action may have been approved before its values were asked about.
			return "", 0, time.Since(stepStart).Milliseconds(), ofApproval(CrewshipApprovalStepKey(step.ID, CrewshipApprovalBinding(routineOperationKey(ctx, runID, step.ID), step.Action, args)), err)
		}
	}

	req := CrewshipRequest{
		Verb:            step.Action,
		ChatOriginID:    in.ChatOriginID,
		StartedByUserID: in.startedByUser(),
		OperationKey:    routineOperationKey(ctx, runID, step.ID),
		StepID:          step.ID,
		Args:            args,
		WorkspaceID:     in.WorkspaceID,
		// The AUTHOR crew, not the invoker: a routine acts as the crew that
		// owns it, so that crew's autonomy level is what bounds the action
		// and that crew is what the created row is attributed to. Same rule
		// buildNestedRunInput applies to a nested routine's identity.
		CrewID:  in.AuthorCrewID,
		AgentID: in.AuthorAgentID,
		RunID:   runID,
		// Anything this verb creates belongs to THIS chain. The internal
		// routes record author_run_id, so an automation reacting to the
		// resulting event resolves this run and inherits depth+1 rather than
		// starting a fresh budget — which is what would make the cap
		// unenforceable across the journal hop.
		ChainDepth: in.ChainDepth,
	}
	// On resume, a waitpoint this step already opened is the approval (or
	// pending question) for this exact call: pass it so an approved one is
	// honoured without asking twice.
	if finder, ok := e.waitpoints.(WaitpointResumer); ok && in.resume && runID != "" {
		key := CrewshipApprovalStepKey(step.ID, CrewshipApprovalBinding(req.OperationKey, req.Verb, req.Args))
		tok, ferr := finder.FindApprovalForStep(ctx, runID, key)
		if ferr != nil {
			// Asking again would open a second card and ignore a decision
			// already made; fail the step instead, as the wait step does.
			return "", 0, time.Since(stepStart).Milliseconds(), fmt.Errorf("crewship step %q: look up its approval: %w", step.ID, ferr)
		}
		if tok != "" {
			req.ApprovalToken = tok
		}
	}
	out, err := e.crewship.Do(ctx, req)
	var held *CrewshipApprovalRequired
	if errors.As(err, &held) {
		return e.awaitCrewshipApproval(ctx, step, in, runID, depth, req, held, stepStart, agree)
	}
	if err != nil {
		return "", 0, 0, fmt.Errorf("crewship step %q (%s): %w", step.ID, step.Action, err)
	}
	return out, 0, time.Since(stepStart).Milliseconds(), nil
}

// awaitCrewshipApproval turns a held autonomy decision into the same durable
// approval a `wait: approval` step uses: one inbox card naming the action,
// the run parks (top-level runs) or blocks (nested), and an approval repeats
// the call once with the waitpoint token and the SAME operation key.
// Denial, timeout and cancellation fail the step as what they are. The
// crew's autonomy level is never changed.
//
// Like any crewship step, a crash after the route wrote but before the step
// output is persisted re-runs the step on resume, and the still-approved
// waitpoint lets it through again. Every verb that can wait here is a route
// that records the operation key with its write (#5332, routine step effects
// in internal/api), so that second call is answered from the first write and
// one approval authorises at most one write.
func (e *Executor) awaitCrewshipApproval(ctx context.Context, step Step, in RunInput, runID string, depth int, req CrewshipRequest, held *CrewshipApprovalRequired, stepStart time.Time, agree func() error) (string, float64, int64, error) {
	elapsed := func() int64 { return time.Since(stepStart).Milliseconds() }
	if e.waitpoints == nil || runID == "" {
		return "", 0, elapsed(), fmt.Errorf("crewship step %q: %w — no approval store is wired, so the routine cannot wait", step.ID, held)
	}
	token := req.ApprovalToken
	binding := CrewshipApprovalBinding(req.OperationKey, req.Verb, req.Args)
	if token == "" {
		argsJSON, _ := json.Marshal(req.Args)
		created, err := e.waitpoints.CreateApproval(ctx, WaitpointApprovalRequest{
			WorkspaceID:   in.WorkspaceID,
			PipelineRunID: runID,
			// Bound to this exact call: another foreach item or other
			// arguments get their own approval.
			StepID:         CrewshipApprovalStepKey(step.ID, binding),
			Title:          fmt.Sprintf("Approve %s from a routine", step.Action),
			Prompt:         fmt.Sprintf("The crew's autonomy level (%s) requires approval for %s. Step %q will run %s with these arguments once approved:\n\n%s", held.Level, held.Action, step.ID, step.Action, argsForPrompt(argsJSON, binding)),
			InvokingCrewID: in.InvokingCrewID,
			TimeoutSec:     step.TimeoutSec,
			// Every held action is decided by a person: no standing grant
			// approves it, and none is offered.
			NoStandingTrust: true,
		})
		if err != nil {
			// The run may have died while the waitpoint was being written:
			// whatever of it was stored must not stay actionable.
			if ctx.Err() != nil {
				e.cancelRunWaitpoints(ctx, runID)
			}
			return "", 0, elapsed(), fmt.Errorf("crewship step %q create approval: %w", step.ID, err)
		}
		token = created
	}
	approved, state, err := e.awaitDecision(ctx, step, in, runID, depth, token)
	if err != nil {
		return "", 0, elapsed(), err
	}
	if !approved {
		if state == "timed_out" || state == "cancelled" {
			return "", 0, elapsed(), fmt.Errorf("crewship step %q (%s): approval %s", step.ID, step.Action, strings.ReplaceAll(state, "_", " "))
		}
		return "", 0, elapsed(), fmt.Errorf("crewship step %q (%s): approval denied", step.ID, step.Action)
	}
	// The person decided, possibly long after the run started and after its
	// request was gone. Before the approved action runs, the person who
	// started the run and the routine itself must still be valid (#5354).
	if err := e.checkStillAllowedToContinue(ctx, in); err != nil {
		return "", 0, elapsed(), fmt.Errorf("crewship step %q (%s) after approval: %w", step.ID, step.Action, err)
	}
	if err := agree(); err != nil {
		return "", 0, elapsed(), ofApproval(CrewshipApprovalStepKey(step.ID, binding), err)
	}
	req.ApprovalToken = token
	out, err := e.crewship.Do(ctx, req)
	if err != nil {
		return "", 0, elapsed(), fmt.Errorf("crewship step %q (%s) after approval: %w", step.ID, step.Action, err)
	}
	return out, 0, elapsed(), nil
}

// awaitDecision parks a top-level run on token, or blocks a called one until it is
// decided. state is the waitpoint's own when it was not approved.
func (e *Executor) awaitDecision(ctx context.Context, step Step, in RunInput, runID string, depth int, token string) (approved bool, state string, err error) {
	status := func() string {
		if reader, ok := e.waitpoints.(WaitpointStatusReader); ok {
			if st, serr := reader.WaitpointStatus(ctx, token); serr == nil {
				return st
			}
		}
		return ""
	}
	if depth == 0 && in.Mode == ModeRun && e.runStore != nil && in.pipeline != nil {
		if st := status(); st == "" || st == "pending" {
			if err := e.runStore.MarkWaiting(ctx, runID, step.ID); err != nil {
				return false, "", fmt.Errorf("%s step %q mark waiting: %w", step.Type, step.ID, err)
			}
			return false, "", &suspendError{token: token, stepID: step.ID}
		}
	}
	e.signalHumanWait(ctx, in, runID, step.ID, token)
	approved, err = e.waitpoints.WaitFor(ctx, token)
	if ctx.Err() != nil {
		// The run died mid-wait: cancel its waitpoints so the card stops
		// being actionable, as the wait step does. Detached context — ctx
		// is already cancelled.
		e.cancelRunWaitpoints(ctx, runID)
		return false, "", ctx.Err()
	}
	if err != nil {
		return false, "", fmt.Errorf("%s step %q wait for approval: %w", step.Type, step.ID, err)
	}
	if !approved {
		state = status()
	}
	return approved, state, nil
}

// approvalArgsShown bounds the arguments printed on the approval card.
const approvalArgsShown = 4000

// argsForPrompt prints the arguments the approval executes. When they are
// too long to show, it says so — with the full size and the binding hash
// the approval is tied to — instead of cutting them off silently, so a
// person never approves arguments they were not shown without knowing it.
func argsForPrompt(argsJSON []byte, binding string) string {
	shown := argsJSON
	if len(shown) > approvalArgsShown {
		cut := approvalArgsShown
		for cut > 0 && !utf8.RuneStart(argsJSON[cut]) {
			cut-- // never split a character
		}
		shown = argsJSON[:cut]
	}
	// Fenced, so markdown in author-controlled strings is shown as text,
	// not rendered on the card; the fence outgrows any backtick run inside.
	fence := "```"
	for strings.Contains(string(shown), fence) {
		fence += "`"
	}
	out := fence + "json\n" + string(shown) + "\n" + fence
	if len(shown) < len(argsJSON) {
		out += fmt.Sprintf("\n\n[Arguments truncated: showing %d of %d bytes. The approval applies only to the full arguments with binding %s. Deny it if you need to see the rest.]",
			len(shown), len(argsJSON), binding)
	}
	return out
}

// renderCrewshipArgs template-renders string values (including strings nested
// inside maps and slices) against the run's render context, leaving non-string
// values verbatim. Same treatment call_pipeline gives nested inputs, extended
// through containers because an issue's `labels` is a list of strings and a
// relation's payload is an object.
func renderCrewshipArgs(args map[string]any, render RenderContext) map[string]any {
	if len(args) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = renderCrewshipValue(v, render)
	}
	return out
}

func renderCrewshipValue(v any, render RenderContext) any {
	switch t := v.(type) {
	case string:
		return Render(t, render)
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, inner := range t {
			m[k] = renderCrewshipValue(inner, render)
		}
		return m
	case []any:
		s := make([]any, len(t))
		for i, inner := range t {
			s[i] = renderCrewshipValue(inner, render)
		}
		return s
	default:
		return v
	}
}

// The logical path distinguishes foreach items while retries retain a key.
func routineOperationKey(ctx context.Context, runID, stepID string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + executionIn(ctx).path + "\x00" + stepID))
	return fmt.Sprintf("routine:%x", sum)
}

// signalHumanWait calls in.OnHumanWait before a nested step blocks on token,
// but only while the waitpoint is pending: a decided one (a standing grant,
// a resumed run) resolves at once and keeps nobody waiting.
func (e *Executor) signalHumanWait(ctx context.Context, in RunInput, runID, stepID, token string) {
	if in.OnHumanWait == nil {
		return
	}
	if reader, ok := e.waitpoints.(WaitpointStatusReader); ok {
		if st, err := reader.WaitpointStatus(ctx, token); err != nil || st != "pending" {
			return
		}
	}
	in.OnHumanWait(runID, stepID, token)
}

// checkStillAllowedToContinue re-checks a run that waited for a person: the
// invoking user's standing, and that the routine still exists and may run
// (not deleted, not disabled or proposed).
func (e *Executor) checkStillAllowedToContinue(ctx context.Context, in RunInput) error {
	if err := e.checkInvokingUser(ctx, in); err != nil {
		return err
	}
	if in.pipeline == nil || e.store == nil || e.store.db == nil {
		return nil
	}
	var status string
	err := e.store.db.QueryRowContext(ctx, `SELECT COALESCE(status, 'active') FROM pipelines WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		in.pipeline.ID, in.WorkspaceID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("the routine was deleted while the run waited")
	}
	if err != nil {
		return fmt.Errorf("routine availability check: %w", err)
	}
	if !routineStatusRunnable(status) {
		return fmt.Errorf("the routine is %s and cannot continue", status)
	}
	return nil
}

// cancelRunWaitpoints cancels the run's pending waitpoints on a detached
// context, for a run whose own context is already gone. A run that goes on in
// the next server finds its card there again; a called routine starts anew,
// under another id, and asks again.
func (e *Executor) cancelRunWaitpoints(ctx context.Context, runID string) {
	if registered, _ := ctx.Value(registeredRunKey{}).(string); registered == runID && e.runs.EndsWithServer(ctx) {
		return
	}
	if wc, ok := e.waitpoints.(WaitpointCanceller); ok {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = wc.CancelWaitpointsForRun(cctx, runID)
		cancel()
	}
}
