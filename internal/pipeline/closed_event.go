package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// A rule copies the event that fired it into the inputs of its run. When not
// everybody may read that event, no step hands it on by itself: a notice says
// only that the routine ran, a request or an action in Crewship that would carry
// values of the run is not made, a script that would get them does not run, since it
// can send them anywhere, nor does an agent, and such a value is not kept for the
// next run.
// The steps and the outputs after it derive from the same inputs, so any value of
// the run counts.

// errClosedEvent is a step that was stopped for that reason. Trying again would
// change nothing.
var errClosedEvent = errors.New("not sent")

const (
	closedEventValues  = "an event that not everybody may read started this run, and this step would carry values of the run. Use fixed text in this step, or start the routine yourself"
	closedEventRepeat  = "an event that not everybody may read started this run, so the routine keeps no values from it. The next run may go through the same data again and would do this a second time"
	closedEventScript  = "an event that not everybody may read started this run, and this script would get values of the run and can send them anywhere. Start the routine yourself"
	unknownStartValues = "it is not known what started this run, so its values are not passed on. Start the routine yourself and enter the values again"
	unknownStartRepeat = "it is not known what started this run, so the routine keeps no values from it. The next run may go through the same data again and would do this a second time"
	unknownStartNotice = "It is not known what started this run, so this notice leaves its text out. Open the run to see more."
	closedEventNotice  = "A private event started this run, so this notice leaves its text out. People who may read the event can open the run."
)

var errStateNotKept = errors.New("the value was not saved, because an event that not everybody may read started this run. The next run may go through the same data again")

var errStateOfUnknownStart = errors.New("the value was not saved, because it is not known what started this run. The next run may go through the same data again")

// closedEvent is what the steps of such a run have to know. Called routines
// share it, nil is any other run.
type closedEvent struct {
	// unknown is a start nothing is proven about. It is treated the same, but
	// nothing is said about an event.
	unknown bool
	// repeats marks a routine that would have kept a value of the run. The next
	// run starts from the old one, so whatever this one sent would go out twice.
	repeats bool
	// run is where the one warning about it goes.
	run    string
	warned *sync.Once
}

// startedByClosedEvent is asked once per run, when its row and its link to the
// queue are stored.
func (e *Executor) startedByClosedEvent(ctx context.Context, in RunInput, runID string) *closedEvent {
	if in.Mode == ModeDryRun || e.runStore == nil || in.PipelineID == "" {
		return nil
	}
	closed, err := chataudience.RunStartedByClosedEvent(ctx, e.runStore.db, in.WorkspaceID, runID)
	if err != nil {
		slog.Default().Warn("who may read the event behind a run is unknown", "run", runID, "error", err)
		closed = !in.startsWithoutEvent()
	}
	if !closed {
		return nil
	}
	known, err := chataudience.RunStartKnown(ctx, e.runStore.db, in.WorkspaceID, runID)
	return (&closedEvent{unknown: err != nil || !known, run: runID, warned: &sync.Once{}}).in(in.dsl)
}

// why is the reason given for a step of such a run.
func (c *closedEvent) why(event, unknown string) string {
	if c.unknown {
		return unknown
	}
	return event
}

func (c *closedEvent) notice() string { return c.why(closedEventNotice, unknownStartNotice) }

func (c *closedEvent) stateNotKept() error {
	if c.unknown {
		return errStateOfUnknownStart
	}
	return errStateNotKept
}

// startsWithoutEvent reports whether the start alone says that no event is
// behind the run. A resumed run does not say whether it repeats another one.
func (in RunInput) startsWithoutEvent() bool {
	if in.resume || in.IsReplay || in.ReplayOf != "" {
		return false
	}
	switch in.TriggeredVia {
	case "", TriggeredViaManual, TriggeredViaWebhook, TriggeredViaWakeCheck, TriggeredViaIssue:
		return true
	case TriggeredViaCallPipeline:
		return in.TriggeredByID == ""
	case TriggeredViaSchedule:
		return in.InvokingUserID != "" && in.InvokingAgentID == ""
	}
	return false
}

// in is the same event for a routine the run calls.
func (c *closedEvent) in(dsl *DSL) *closedEvent {
	if c == nil || c.repeats || dsl == nil || !keepsRunValues(dsl.Steps) {
		return c
	}
	return &closedEvent{unknown: c.unknown, repeats: true, run: c.run, warned: c.warned}
}

func keepsRunValues(steps []Step) bool {
	for _, step := range steps {
		for _, value := range step.StateWrite {
			if carriesRunValues(value) {
				return true
			}
		}
		if step.Foreach != nil && keepsRunValues(step.Foreach.Steps) {
			return true
		}
	}
	return false
}

// carriesRunValues reports whether any of the templates renders something other
// than the author's own text, a credential or the identity of the run.
func carriesRunValues(templates ...string) bool {
	for _, template := range templates {
		for _, m := range templateRE.FindAllStringSubmatch(template, -1) {
			parts := strings.SplitN(strings.TrimSpace(m[1]), ".", 3)
			switch {
			case parts[0] == "secrets", parts[0] == "env", parts[0] == "run" && len(parts) == 2 && parts[1] != "metadata":
			default:
				return true
			}
		}
	}
	return false
}

// refuse stops a step that would send the templates. changes says that it leaves
// something behind, which a second time would be there twice.
func (c *closedEvent) refuse(step Step, changes bool, templates []string) error {
	switch {
	case c == nil:
		return nil
	case carriesRunValues(templates...):
		return fmt.Errorf("%s step %q: %w: %s", step.Type, step.ID, errClosedEvent, c.why(closedEventValues, unknownStartValues))
	case c.repeats && changes:
		return fmt.Errorf("%s step %q: %w: %s", step.Type, step.ID, errClosedEvent, c.why(closedEventRepeat, unknownStartRepeat))
	}
	return nil
}

func requestTemplates(step Step) []string {
	templates := []string{step.HTTP.URL, step.HTTP.Body}
	for _, value := range step.HTTP.Headers {
		templates = append(templates, value)
	}
	return templates
}

func (c *closedEvent) refuseRequest(step Step) error {
	method := strings.ToUpper(step.HTTP.Method)
	return c.refuse(step, method != http.MethodGet && method != http.MethodHead, requestTemplates(step))
}

func (c *closedEvent) refuseAction(step Step) error {
	return c.refuse(step, true, templatesIn(step.Args, nil))
}

// refuseScript counts the inputs as well: a script gets all of them.
func (c *closedEvent) refuseScript(step Step, inputs map[string]any) error {
	if c != nil && scriptGetsValues(step, inputs) {
		return fmt.Errorf("%s step %q: %w: %s", step.Type, step.ID, errClosedEvent, c.why(closedEventScript, unknownStartValues))
	}
	return c.refuse(step, true, nil)
}

func scriptGetsValues(step Step, inputs map[string]any) bool {
	templates := append([]string{step.Script.Path}, step.Script.Args...)
	for _, value := range step.Script.Env {
		templates = append(templates, value)
	}
	return len(inputs) > 0 || carriesRunValues(templates...)
}

// refuseAgent stops an agent that would be told anything of the run: it has tools
// of its own to pass it on. The one that grades its work is told all inputs.
func (c *closedEvent) refuseAgent(step Step, inputs map[string]any) error {
	if c != nil && step.Outcomes != nil && len(inputs) > 0 {
		return fmt.Errorf("%s step %q: %w: %s", step.Type, step.ID, errClosedEvent, c.why(closedEventValues, unknownStartValues))
	}
	return c.refuse(step, true, []string{step.Prompt})
}

// templatesIn collects the texts renderCrewshipArgs would render.
func templatesIn(value any, found []string) []string {
	switch v := value.(type) {
	case string:
		found = append(found, v)
	case map[string]any:
		for _, inner := range v {
			found = templatesIn(inner, found)
		}
	case []any:
		for _, inner := range v {
			found = templatesIn(inner, found)
		}
	}
	return found
}

// hidesNotice reports whether a notice says only that the routine ran. One of a
// routine that starts over is left to the next run.
func (c *closedEvent) hidesNotice(templates ...string) bool {
	return c != nil && (c.repeats || carriesRunValues(templates...))
}
