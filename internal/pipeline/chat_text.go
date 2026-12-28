package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// A run an agent started from a chat carries what was said there. The person who
// asked for it decides, for each sending, whether that text goes where more people
// or somebody outside can read it: they see the address, the readers and exactly
// what is sent. Without a person who may decide, the step stops.

const (
	chatTextNobody = "the text of this run comes from a chat, and nobody who may share that chat asked for the run. Use fixed text in this step, or start the routine yourself"
	chatTextRole   = "the text of this run comes from a chat. Only an owner, admin or manager can agree to send it on, and the person who asked for this run has another role. Ask for that role, use fixed text in this step, or start the routine yourself"
	chatTextDenied = "the person who asked for this run did not agree to send text from the chat"
	chatTextLate   = "nobody agreed in time to send text from the chat"
	chatTextLong   = "the text from the chat is too long to be shown for a decision"
	chatTextScript = "the text of this run comes from a chat, and this script would get it and can send it anywhere. Start the routine yourself"
	chatTextHook   = "the text of this run comes from a chat, and a hook cannot ask whether to send it. Use fixed text in the hook, or a step of its own"
	chatTextNotice = "The text of this run comes from a chat, so this notice leaves it out. People who may read the chat can open the run."
)

var errChatStateNotKept = errors.New("the value was not saved, because it comes from a chat that not everybody may read. The next run may go through the same data again")

// maxSentText is the most a card shows. Nothing is sent that was not shown whole.
const maxSentText = 200_000

// chatText marks a run with such text. Called routines share it.
type chatText struct {
	// run is the stored run that the cards and the one warning belong to.
	run    string
	warned *sync.Once
	asking *sync.Mutex
	// What the stored run was started with. A called routine has its own.
	dsl        *DSL
	slug, crew string
	inputs     map[string]any
}

func (e *Executor) startedFromChat(ctx context.Context, in RunInput, runID string) *chatText {
	if in.closedEvent != nil || in.Mode == ModeDryRun || e.runStore == nil || in.PipelineID == "" {
		return nil
	}
	source, err := chataudience.ChatTextOfRun(ctx, e.runStore.db, in.WorkspaceID, runID)
	if err != nil {
		slog.Default().Warn("who may read the chat behind a run is unknown", "run", runID, "error", err)
		if in.ChatOriginID == "" && in.TriggeredVia != TriggeredViaCallPipeline && in.TriggeredVia != TriggeredViaIssue && in.startsWithoutEvent() {
			return nil
		}
	} else if source == nil {
		return nil
	}
	t := &chatText{run: runID, warned: &sync.Once{}, asking: &sync.Mutex{}, dsl: in.dsl, crew: in.AuthorCrewID, inputs: in.Inputs}
	if in.pipeline != nil {
		// The run gets the crew of its author only when its steps start.
		t.slug, t.crew = in.pipeline.Slug, in.pipeline.AuthorCrewID
	}
	return t
}

// sending is one thing that would leave the chat, as the card shows it.
type sending struct{ where, readers, text string }

const SendApprovalMarker = "#send:"

// IsSendApprovalStepKey reports whether a waitpoint asks about text from a chat.
// Only the person who asked for the run decides it.
func IsSendApprovalStepKey(stepID string) bool { return strings.Contains(stepID, SendApprovalMarker) }

// agreeToSend returns once the person has agreed to exactly this sending of this
// step. Anything else about it is another question.
func (e *Executor) agreeToSend(ctx context.Context, step Step, in RunInput, runID string, depth int, s sending) error {
	if len(s.text) > maxSentText {
		return fmt.Errorf("%s step %q: %w: %s", step.Type, step.ID, errClosedEvent, chatTextLong)
	}
	what := strings.Join([]string{routineOperationKey(ctx, runID, step.ID), s.where, s.readers, s.text}, "\x00")
	return e.askAsker(ctx, step, in, in.chatText.run, depth, step.ID, what, "Send text from a private chat?", func() string {
		return fmt.Sprintf("Routine %s, step %s\n\n**Where:** %s\n\n**Who will see it:** %s\n\n**What is sent:**\n\n%s\n\nYour answer counts for this one sending only.",
			inlineText(routineDisplayName(in.dsl)), inlineText(step.ID), inlineText(s.where), s.readers, fenced(s.text))
	})
}

// askAsker returns once the person who asked for the run has agreed to what, and
// still may. The question is found again under about and what.
func (e *Executor) askAsker(ctx context.Context, step Step, in RunInput, run string, depth int, about, what, title string, prompt func() string) error {
	key := ""
	stop := func(why string) error {
		err := fmt.Errorf("%s step %q: %w: %s", step.Type, step.ID, errClosedEvent, why)
		if key == "" {
			return err
		}
		return stoppedApproval{stepKey: key, asker: true, error: err}
	}
	source, err := chataudience.ChatTextOfRun(ctx, e.runStore.db, in.WorkspaceID, run)
	if err != nil {
		return fmt.Errorf("%s step %q: who may send text from the chat: %w", step.Type, step.ID, err)
	}
	if source != nil && source.LacksRole {
		return stop(chatTextRole)
	}
	if source == nil || !source.MaySend || e.waitpoints == nil {
		return stop(chatTextNobody)
	}
	sum := sha256.Sum256([]byte(source.ChatID + "\x00" + what))
	key = about + SendApprovalMarker + hex.EncodeToString(sum[:])
	token, err := e.openQuestion(ctx, in, run, key, title, source.PersonID, prompt)
	if err != nil {
		if ctx.Err() != nil {
			e.cancelRunWaitpoints(ctx, run)
		}
		return fmt.Errorf("%s step %q: %w", step.Type, step.ID, err)
	}
	approved, state, err := e.awaitDecision(ctx, step, in, run, depth, token)
	if err != nil {
		return err
	}
	if !approved {
		if state == "timed_out" {
			return reportedStop{stop(chatTextLate)}
		}
		return reportedStop{stop(chatTextDenied)} // The one who asked said no.
	}
	if err := e.checkStillAllowedToContinue(ctx, in); err != nil {
		return fmt.Errorf("%s step %q after approval: %w", step.Type, step.ID, err)
	}
	// The answer may be old. The one who gave it must still be allowed to.
	var by string
	if err := e.runStore.db.QueryRowContext(ctx, `SELECT COALESCE(decided_by_user_id,'') FROM pipeline_waitpoints WHERE token=? AND workspace_id=? AND pipeline_run_id=? AND step_id=? AND status='approved'`,
		token, in.WorkspaceID, run, key).Scan(&by); err != nil {
		return fmt.Errorf("%s step %q: read its approval: %w", step.Type, step.ID, err)
	}
	allowed, err := sendDeciderAllowed(ctx, e.runStore.db, in.WorkspaceID, run, by)
	if err != nil {
		return fmt.Errorf("%s step %q: %w", step.Type, step.ID, err)
	}
	if !allowed {
		return stop(chatTextNobody)
	}
	return nil
}

// openQuestion finds the card or creates it. Steps that run side by side share one.
func (e *Executor) openQuestion(ctx context.Context, in RunInput, run, key, title, person string, prompt func() string) (string, error) {
	in.chatText.asking.Lock()
	defer in.chatText.asking.Unlock()
	if finder, ok := e.waitpoints.(WaitpointResumer); ok {
		if token, err := finder.FindApprovalForStep(ctx, run, key); err != nil || token != "" {
			return token, err
		}
	}
	text := prompt()
	if len(text) > maxSentText+10_000 {
		return "", fmt.Errorf("%w: %s", errClosedEvent, chatTextLong)
	}
	return e.waitpoints.CreateApproval(ctx, WaitpointApprovalRequest{
		WorkspaceID: in.WorkspaceID, PipelineRunID: run, StepID: key, Title: title, Prompt: text,
		InvokingCrewID: in.InvokingCrewID, OnlyUserID: person, NoStandingTrust: true,
	})
}

// SendDeciderAllowed reports whether userID may see and decide the card of a run.
func SendDeciderAllowed(ctx context.Context, db chataudience.Queryer, workspaceID, runID, userID string) (bool, error) {
	return sendDeciderAllowed(ctx, db, workspaceID, runID, userID)
}

func sendDeciderAllowed(ctx context.Context, db chataudience.Queryer, workspaceID, runID, userID string) (bool, error) {
	source, err := chataudience.ChatTextOfRun(ctx, db, workspaceID, runID)
	return err == nil && userID != "" && source != nil && source.MaySend && source.PersonID == userID, err
}

// onlyAsker reports whether all recipients are the person who asked for the run.
func (e *Executor) onlyAsker(ctx context.Context, in RunInput, recipients []notifyRecipient) bool {
	source, err := chataudience.ChatTextOfRun(ctx, e.runStore.db, in.WorkspaceID, in.chatText.run)
	if err != nil || source == nil || source.PersonID == "" {
		return false
	}
	for _, r := range recipients {
		if r.UserID != source.PersonID {
			return false
		}
	}
	return true
}

// labelledSecrets renders a credential as its name.
func labelledSecrets(step Step, render RenderContext) RenderContext {
	names := map[string]string{}
	for name := range secretTypesInStep(step) {
		names[name] = "[secret: " + name + "]"
	}
	render.Secrets = names
	return render
}

// requestSending is a request as it goes out, with names in place of credentials.
func requestSending(step Step, render RenderContext) sending {
	render = labelledSecrets(step, render)
	lines := make([]string, 0, len(step.HTTP.Headers)+1)
	for name, value := range step.HTTP.Headers {
		lines = append(lines, name+": "+Render(value, render))
	}
	sort.Strings(lines)
	if ref := step.HTTP.CredentialRef; ref != nil {
		lines = append(lines, "[secret: "+ref.Type+"]")
	}
	head := ""
	if len(lines) > 0 {
		head = strings.Join(lines, "\n") + "\n\n"
	}
	return sending{
		where:   strings.ToUpper(step.HTTP.Method) + " " + Render(step.HTTP.URL, render),
		readers: "Whoever can read what this address receives. It is outside Crewship.",
		text:    head + Render(step.HTTP.Body, render),
	}
}

func inlineText(s string) string {
	return "`" + strings.NewReplacer("`", "'", "\n", " ", "\r", " ").Replace(s) + "`"
}

// fenced shows text as it is. The fence outgrows any run of backticks inside.
func fenced(s string) string {
	fence := "```"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	return fence + "\n" + s + "\n" + fence
}
