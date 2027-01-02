package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// StopAudit lists the automations and agents whose routines would stop at a step
// or do less there. It names them and says why, never what they carry.
type StopAudit struct {
	ReadOnly bool `json:"read_only"`
	// Automations stop when the event that fired them is not open to everybody.
	Automations []StopAuditRecord `json:"automations"`
	// UnattendedAgents run without a person and started these routines before.
	// Nothing stops them now; they are what a rule about such agents would stop.
	// There is one record for every pair of an agent and a routine, and the limit
	// and the total count these pairs.
	UnattendedAgents []StopAuditRecord `json:"unattended_agents"`
	AutomationsTotal int               `json:"automations_total"`
	AgentsTotal      int               `json:"unattended_agents_total"`
	MissingTables    []string          `json:"missing_tables"`
	Truncated        bool              `json:"truncated"`
}

type StopAuditRecord struct {
	WorkspaceID string `json:"workspace_id"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	// StartedBy is the event of an automation, or schedule, webhook and issue.
	StartedBy []string          `json:"started_by"`
	Routine   string            `json:"routine,omitempty"`
	Findings  []StopAuditReason `json:"findings"`
}

type StopAuditReason struct {
	// Routine is the one that has the step, which can be a called one.
	Routine string `json:"routine,omitempty"`
	Step    string `json:"step,omitempty"`
	Type    string `json:"type,omitempty"`
	// Effect is stops, without_text, not_saved or unknown.
	Effect string `json:"effect"`
	Reason string `json:"reason"`
}

const (
	stopAuditStops   = "stops"
	stopAuditNoText  = "without_text"
	stopAuditUnsaved = "not_saved"
	stopAuditUnknown = "unknown"
)

// AuditStops reads only. It works on the database of an older version as well.
func AuditStops(ctx context.Context, db *sql.DB, limit int) (StopAudit, error) {
	out := StopAudit{ReadOnly: true, Automations: []StopAuditRecord{}, UnattendedAgents: []StopAuditRecord{}, MissingTables: []string{}}
	if limit < 1 || limit > 1000 {
		return out, fmt.Errorf("limit must be between 1 and 1000")
	}
	missing := map[string]bool{}
	for _, table := range []string{"automations", "pipelines", "pipeline_runs", "agents", "missions", "recurring_issues"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
			return out, err
		}
		if n == 0 {
			missing[table] = true
			out.MissingTables = append(out.MissingTables, table)
		}
	}
	routines := map[string]string{}
	if !missing["pipelines"] {
		if err := eachRow(ctx, db, `SELECT workspace_id,slug,definition_json FROM pipelines WHERE deleted_at IS NULL`, 3, func(v []string) {
			routines[v[0]+"\x00"+v[1]] = v[2]
		}); err != nil {
			return out, err
		}
	}
	keep := func(list *[]StopAuditRecord, total *int, r StopAuditRecord) {
		if len(r.Findings) == 0 {
			return
		}
		if *total++; len(*list) < limit {
			*list = append(*list, r)
		} else {
			out.Truncated = true
		}
	}
	if !missing["automations"] {
		if err := eachRow(ctx, db, `SELECT workspace_id,id,name,event_type,action_kind,action_config_json FROM automations WHERE enabled=1 AND deleted_at IS NULL ORDER BY workspace_id,name,id`, 6, func(v []string) {
			if !chataudience.EventMayBeClosed(v[3]) {
				return
			}
			r := StopAuditRecord{WorkspaceID: v[0], ID: v[1], Name: v[2], StartedBy: []string{v[3]}}
			var action struct {
				Routine string         `json:"routine_slug"`
				Inputs  map[string]any `json:"inputs"`
			}
			switch err := json.Unmarshal([]byte(v[5]), &action); {
			case err != nil:
				r.Findings = []StopAuditReason{{Effect: stopAuditUnknown, Reason: "the rule cannot be read"}}
			case v[4] == "issue":
				r.Findings = []StopAuditReason{{Type: "issue", Effect: stopAuditNoText, Reason: "the issue is opened without the text of the event"}}
			default:
				r.Routine = action.Routine
				r.Findings = stopsOf(routines, v[0], action.Routine, action.Inputs, false, nil)
			}
			keep(&out.Automations, &out.AutomationsTotal, r)
		}); err != nil {
			return out, err
		}
	}
	if missing["agents"] || missing["pipeline_runs"] || missing["pipelines"] {
		return out, nil
	}
	issue := `0`
	for table, open := range map[string]string{"missions": `w.mission_type='issue' AND w.status NOT IN ('COMPLETED','DONE','FAILED','CANCELLED')`, "recurring_issues": `w.enabled=1`} {
		if !missing[table] {
			issue += ` OR EXISTS (SELECT 1 FROM ` + table + ` w WHERE w.workspace_id=a.workspace_id AND w.assignee_type='agent' AND w.assignee_id=a.id AND ` + open + `)`
		}
	}
	err := eachRow(ctx, db, `SELECT * FROM (SELECT a.workspace_id,a.id,a.name,
 a.schedule_enabled=1 AND COALESCE(a.schedule_cron,'')<>'' AS planned,COALESCE(a.webhook_secret,'')<>'' AS hooked,(`+issue+`) AS assigned,started.pipeline_slug
 FROM agents a JOIN (SELECT DISTINCT workspace_id,invoking_agent_id,pipeline_slug FROM pipeline_runs WHERE COALESCE(invoking_agent_id,'')<>'') started
  ON started.invoking_agent_id=a.id AND started.workspace_id=a.workspace_id
 WHERE a.deleted_at IS NULL) WHERE planned OR hooked OR assigned ORDER BY 1,3,2,7`, 7, func(v []string) {
		r := StopAuditRecord{WorkspaceID: v[0], ID: v[1], Name: v[2], Routine: v[6]}
		for i, by := range []string{"schedule", "webhook", "issue"} {
			if v[3+i] == "1" {
				r.StartedBy = append(r.StartedBy, by)
			}
		}
		// What the agent passes is not known before it does.
		r.Findings = stopsOf(routines, v[0], v[6], nil, true, nil)
		keep(&out.UnattendedAgents, &out.AgentsTotal, r)
	})
	return out, err
}

// stopsOf asks the checks of a real run about every step of the routine and of
// those it calls. passed are the inputs of the start; someInputs says that they
// are unknown and that a routine with declared inputs gets some.
func stopsOf(routines map[string]string, workspace, slug string, passed map[string]any, someInputs bool, path []string) []StopAuditReason {
	for _, seen := range path {
		if seen == slug {
			return nil
		}
	}
	path = append(path[:len(path):len(path)], slug)
	unknown := func(reason string) []StopAuditReason {
		return []StopAuditReason{{Routine: slug, Effect: stopAuditUnknown, Reason: reason}}
	}
	definition, ok := routines[workspace+"\x00"+slug]
	if !ok {
		return unknown("the routine does not exist")
	}
	dsl, err := Parse([]byte(definition))
	if err != nil {
		return unknown("the routine cannot be read")
	}
	inputs := map[string]any{}
	for name := range passed {
		inputs[name] = true
	}
	for _, spec := range dsl.Inputs {
		if spec.Default != nil || someInputs {
			inputs[spec.Name] = true
		}
	}
	found := []StopAuditReason{}
	closed := (&closedEvent{}).in(dsl)
	var walk func(steps []Step)
	walk = func(steps []Step) {
		for _, step := range steps {
			add := func(effect, reason string) {
				found = append(found, StopAuditReason{Routine: slug, Step: step.ID, Type: string(step.Type), Effect: effect, Reason: reason})
			}
			var refused error
			switch {
			case step.Type == StepAgentRun:
				refused = closed.refuseAgent(step, inputs)
			case step.Type == StepCrewship:
				refused = closed.refuseAction(step)
			case step.Type == StepHTTP && step.HTTP != nil:
				refused = closed.refuseRequest(step)
			case step.Type == StepScript && step.Script != nil:
				refused = closed.refuseScript(step, inputs)
			case step.Type == StepNotify:
				add(stopAuditNoText, "the notice says only that the routine ran, when it would repeat values of the run")
			case step.Type == StepCallPipeline:
				found = append(found, stopsOf(routines, workspace, step.PipelineSlug, step.NestedInputs, someInputs, path)...)
			case step.Type == StepForeach && step.Foreach != nil:
				walk(step.Foreach.Steps)
			}
			if refused != nil {
				reason := "it would get values of the run"
				if step.Type == StepHTTP || step.Type == StepCrewship {
					reason = "it would send values of the run"
				}
				if closed.repeats && !stopsWithoutState(step, inputs) {
					reason = "the routine keeps values for its next run, so this could happen twice"
				}
				add(stopAuditStops, reason)
			}
			for _, value := range step.StateWrite {
				if carriesRunValues(value) {
					add(stopAuditUnsaved, "values of the run are not kept for the next run")
					break
				}
			}
			if step.Hooks != nil {
				for _, hook := range []*Step{step.Hooks.Before, step.Hooks.After} {
					if hook != nil {
						walk([]Step{*hook})
					}
				}
			}
		}
	}
	walk(dsl.Steps)
	if dsl.Hooks != nil {
		for _, hook := range []*Step{dsl.Hooks.BeforeAll, dsl.Hooks.AfterAll, dsl.Hooks.OnFailure} {
			if hook != nil {
				walk([]Step{*hook})
			}
		}
	}
	return found
}

// stopsWithoutState reports whether the step stops for the values it carries.
func stopsWithoutState(step Step, inputs map[string]any) bool {
	once := &closedEvent{}
	switch step.Type {
	case StepAgentRun:
		return once.refuseAgent(step, inputs) != nil
	case StepCrewship:
		return once.refuseAction(step) != nil
	case StepHTTP:
		return once.refuseRequest(step) != nil
	}
	return once.refuseScript(step, inputs) != nil
}

func eachRow(ctx context.Context, db *sql.DB, query string, columns int, use func([]string)) error {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		values, into := make([]sql.NullString, columns), make([]any, columns)
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			return err
		}
		row := make([]string, columns)
		for i := range values {
			row[i] = values[i].String
		}
		use(row)
	}
	return rows.Err()
}
