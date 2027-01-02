package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// An agent that is told text from a chat has tools and notes of its own. Before the
// first one is told, the person who asked sees every agent of the run and what it
// gets. That holds for the agent they asked in the chat as well: nothing records
// what it could do and who could read its work at that time.

const chatTextChangedRoutine = "the text of this run comes from a chat, and a routine it uses was changed while it runs. Start it again"

const chatTextUnknownAgent = "the text of this run comes from a chat, and it cannot be told who would get it"

// told is an agent that gets text of the run.
type told struct {
	Routine, Step, Job string
	Agent              AgentAccess
	Gets               []string
	Maybe, Each        bool
}

type toldKey struct{}

// toldAgent is asked before every single call of an agent, also a repeated one. It
// returns AgentStepRequest.StillAgreed.
type toldAgent func(ctx context.Context, crewID, slug string) (func(context.Context) (string, error), error)

// runningRoutine is a called routine on the way from the run to a step.
type runningRoutine struct{ slug, definition string }

func agentKey(crewID, slug string) string { return crewID + "/" + slug }

// agreeToTell returns a context in which the agents of the step may be called.
func (e *Executor) agreeToTell(ctx context.Context, step Step, in RunInput, depth int) (context.Context, error) {
	if !getsValues(step, in.Inputs) {
		return ctx, nil
	}
	stop := func(why string) (context.Context, error) {
		return ctx, fmt.Errorf("%s step %q: %w: %s", step.Type, step.ID, errClosedEvent, why)
	}
	source, err := chataudience.ChatTextOfRun(ctx, e.runStore.db, in.WorkspaceID, in.chatText.run)
	if err != nil {
		return ctx, fmt.Errorf("%s step %q: who may be told text from the chat: %w", step.Type, step.ID, err)
	}
	if source == nil {
		return stop(chatTextNobody)
	}
	list, access, called, err := e.toldInRun(ctx, in)
	if err != nil {
		return stop(chatTextUnknownAgent + ": " + err.Error())
	}
	for _, slug := range agentsOf(step, in.Inputs) {
		if _, ok := access[agentKey(in.AuthorCrewID, slug)]; !ok {
			return stop(chatTextUnknownAgent)
		}
	}
	// The card is about the definitions as they are saved now. A step of an older
	// one that is still running is not on it.
	for _, r := range in.running {
		if called[r.slug] != r.definition {
			return stop(chatTextChangedRoutine)
		}
	}
	raw, err := json.Marshal([]any{in.chatText.dsl, in.chatText.inputs, list, called})
	if err != nil {
		return ctx, err
	}
	if err := e.askAsker(ctx, step, in, in.chatText.run, depth, "agents", string(raw), "Give text from a private chat to agents?",
		func() string { return tellPrompt(in, list) }); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, toldKey{}, toldAgent(func(ctx context.Context, crewID, slug string) (func(context.Context) (string, error), error) {
		if slug == step.AgentSlug && !slices.Contains(agentsOf(step, in.Inputs), slug) {
			// Fixed text. Only the one who checks the result gets values.
			return nil, nil
		}
		a, ok := access[agentKey(crewID, slug)]
		if !ok {
			return nil, fmt.Errorf("%w: %s", errClosedEvent, chatTextUnknownAgent)
		}
		still := func(ctx context.Context) (string, error) {
			now, err := chataudience.ChatTextOfRun(ctx, e.runStore.db, in.WorkspaceID, in.chatText.run)
			if err != nil {
				return "", err
			}
			if now == nil || !now.MaySend {
				return "", fmt.Errorf("%w: %s", errClosedEvent, chatTextNobody)
			}
			return a.Hash, nil
		}
		_, err := still(ctx)
		return still, err
	})), nil
}

func getsValues(step Step, inputs map[string]any) bool {
	return carriesRunValues(step.Prompt) || step.Outcomes != nil && len(inputs) > 0
}

// agentsOf are the agents of a step that get values of the run.
func agentsOf(step Step, inputs map[string]any) []string {
	list := []string{}
	if carriesRunValues(step.Prompt) {
		list = append(list, step.AgentSlug)
	}
	if step.Outcomes != nil && (len(inputs) > 0 || len(list) > 0) {
		list = append(list, step.Outcomes.GraderAgentSlug)
	}
	return list
}

// toldInRun lists the agents of the whole run that get its text, the access of each
// and the definition of every called routine.
func (e *Executor) toldInRun(ctx context.Context, in RunInput) ([]told, map[string]AgentAccess, map[string]string, error) {
	reader, ok := e.runner.(AgentAccessReader)
	if !ok {
		return nil, nil, nil, errors.New("the agents of this server cannot be looked up")
	}
	access, definitions := map[string]AgentAccess{}, map[string]string{}
	var list []told
	var walk func(dsl *DSL, steps []Step, crew string, path []string, maybe, each bool) error
	walk = func(dsl *DSL, steps []Step, crew string, path []string, maybe, each bool) error {
		inputs := make([]string, 0, len(dsl.Inputs))
		for _, input := range dsl.Inputs {
			inputs = append(inputs, "input "+input.Name)
		}
		for _, step := range steps {
			maybe := maybe || step.If != ""
			switch {
			case step.Type == StepForeach && step.Foreach != nil:
				if err := walk(dsl, step.Foreach.Steps, crew, path, maybe, true); err != nil {
					return err
				}
			case step.Type == StepCallPipeline:
				if slices.Contains(path, step.PipelineSlug) || len(path) > 20 {
					return fmt.Errorf("the routine %q calls itself", step.PipelineSlug)
				}
				target, err := e.pipes.GetBySlug(ctx, in.WorkspaceID, step.PipelineSlug)
				if err != nil {
					return fmt.Errorf("the routine %q: %w", step.PipelineSlug, err)
				}
				// The same choice of a version as when it is called.
				if in.Mode == ModeRun {
					if target, err = e.store.loadGenericSelected(ctx, target.ID, in.WorkspaceID, nil); err != nil {
						return fmt.Errorf("the routine %q: %w", step.PipelineSlug, err)
					}
				}
				definitions[step.PipelineSlug] = definitionHash(target.DefinitionJSON)
				called, err := Parse([]byte(target.DefinitionJSON))
				if err != nil {
					return fmt.Errorf("the routine %q: %w", step.PipelineSlug, err)
				}
				if err := walk(called, called.Steps, target.AuthorCrewID, append(slices.Clone(path), step.PipelineSlug), maybe, each); err != nil {
					return err
				}
			case step.Type == StepAgentRun:
				add := func(slug, job string, gets []string) error {
					key := agentKey(crew, slug)
					a, ok := access[key]
					if !ok {
						var err error
						if a, err = reader.AgentAccess(ctx, in.WorkspaceID, crew, slug); err != nil {
							return fmt.Errorf("the agent %q: %w", slug, err)
						}
						access[key] = a
					}
					list = append(list, told{Routine: routineDisplayName(dsl), Step: step.ID, Job: job, Agent: a, Gets: gets, Maybe: maybe, Each: each})
					return nil
				}
				if carriesRunValues(step.Prompt) {
					if err := add(step.AgentSlug, "does the step", valueNames(step.Prompt)); err != nil {
						return err
					}
				}
				if step.Outcomes != nil && (len(inputs) > 0 || carriesRunValues(step.Prompt)) {
					if err := add(step.Outcomes.GraderAgentSlug, "checks the result", append(slices.Clone(inputs), "result of step "+step.ID)); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	root := in.chatText
	if root.dsl == nil {
		return nil, nil, nil, errors.New("the routine is not known")
	}
	err := walk(root.dsl, root.dsl.Steps, root.crew, []string{root.slug}, false, false)
	return list, access, definitions, err
}

// valueNames says in words where the values of a template come from.
func valueNames(template string) []string {
	var names []string
	for _, m := range templateRE.FindAllStringSubmatch(template, -1) {
		if !carriesRunValues(m[0]) {
			continue
		}
		parts := strings.Split(strings.TrimSpace(m[1]), ".")
		name := strings.TrimSpace(m[1])
		if len(parts) > 1 && parts[0] == "inputs" {
			name = "input " + parts[1]
		} else if len(parts) > 1 && parts[0] == "steps" {
			name = "result of step " + parts[1]
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func tellPrompt(in RunInput, list []told) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Routine %s\n\n**Who gets it:**\n", inlineText(routineDisplayName(in.chatText.dsl)))
	for _, t := range list {
		fmt.Fprintf(&b, "\n- **%s**, crew %s, %s %s", inlineText(t.Agent.Name), inlineText(t.Agent.CrewName), t.Job, inlineText(t.Step))
		if t.Routine != routineDisplayName(in.chatText.dsl) {
			fmt.Fprintf(&b, " of the routine %s", inlineText(t.Routine))
		}
		gets := make([]string, len(t.Gets))
		for i, name := range t.Gets {
			gets[i] = inlineText(name)
		}
		fmt.Fprintf(&b, ". Gets: %s.", strings.Join(gets, ", "))
		if t.Each {
			b.WriteString(" Once for each item.")
		}
		if t.Maybe {
			b.WriteString(" Only if its condition is met.")
		}
	}
	inputs, _ := json.MarshalIndent(in.chatText.inputs, "", "  ")
	fmt.Fprintf(&b, "\n\n**Text the run starts with:**\n\n%s\n\nThe results of steps are not written yet, so they cannot be shown here.\n\nEach of these agents can pass the text on with its own tools, and keep it in its notes, without asking you again. Owners, admins and managers can read its work.\n\nYour answer counts for this run and these agents only.", fenced(string(inputs)))
	return b.String()
}
