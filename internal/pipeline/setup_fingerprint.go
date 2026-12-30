package pipeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// SetupQuerier reads what the setup digests cover.
type SetupQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// AgentSetup digests how an agent is set up: what decides what it does with
// what it reads. The person who saved a schedule or issued a webhook key
// vouches for this setup, because others may change the agent without having
// that person's access.
//
// It holds nothing that changes by itself: no counters, status, times or
// avatar. A bundled skill counts by its id only, as its text follows the
// server's version. Workspace integrations count once the agent is bound to
// them; opening one to every agent is an OWNER or ADMIN act. The persona lives
// in a file, so its writers renew agents.persona_revision.
func AgentSetup(ctx context.Context, q SetupQuerier, workspaceID, agentID string) (string, error) {
	var parts [][]any
	for _, query := range []string{
		`SELECT 'agent',a.name,a.slug,a.description,a.role_title,a.agent_role,a.lead_mode,a.crew_id,a.cli_adapter,a.llm_provider,a.llm_model,
 a.system_prompt_legacy,a.tool_profile,a.cli_tools,a.memory_enabled,NULLIF(a.mcp_config_json,''),a.restricted_execution_profile,a.persona_revision,NULLIF(c.mcp_config_json,'')
 FROM agents a LEFT JOIN crews c ON c.id=a.crew_id WHERE a.id=? AND a.workspace_id=? AND a.deleted_at IS NULL`,
		`SELECT 'skill',s.id,h.config,CASE WHEN s.source='BUNDLED' THEN NULL ELSE json_array(s.display_name,s.description,s.content,s.credential_requirements) END
 FROM agent_skills h JOIN skills s ON s.id=h.skill_id JOIN agents a ON a.id=h.agent_id WHERE h.agent_id=? AND a.workspace_id=? AND h.enabled=1 ORDER BY s.id`,
		`SELECT 'crew',s.name,s.transport,s.endpoint,s.command,s.args_json,s.env_json,COALESCE(b.config_override_json,s.config_json),b.credential_id,b.env_var_name
 FROM agents a JOIN crew_mcp_servers s ON s.crew_id=a.crew_id AND s.enabled=1 AND s.deleted_at IS NULL
 LEFT JOIN agent_mcp_bindings b ON b.agent_id=a.id AND b.mcp_server_id=s.id AND b.mcp_server_scope='crew'
 WHERE a.id=? AND a.workspace_id=? AND COALESCE(b.enabled,s.default_access='all')=1 ORDER BY s.name`,
		`SELECT 'workspace',s.name,s.transport,s.endpoint,s.command,s.args_json,s.env_json,COALESCE(b.config_override_json,s.config_json),b.credential_id,b.env_var_name,b.enabled
 FROM agents a JOIN agent_mcp_bindings b ON b.agent_id=a.id AND b.mcp_server_scope='workspace'
 JOIN workspace_mcp_servers s ON s.id=b.mcp_server_id AND s.workspace_id=a.workspace_id AND s.enabled=1 AND s.deleted_at IS NULL
 WHERE a.id=? AND a.workspace_id=? ORDER BY s.name`,
	} {
		rows, err := q.QueryContext(ctx, query, agentID, workspaceID)
		if err != nil {
			return "", err
		}
		columns, err := rows.Columns()
		for err == nil && rows.Next() {
			row, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range row {
				into[i] = &row[i]
			}
			if err = rows.Scan(into...); err == nil {
				for i, v := range row {
					if b, ok := v.([]byte); ok {
						row[i] = string(b)
					}
				}
				parts = append(parts, row)
			}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return "", err
		}
	}
	if len(parts) == 0 {
		return "", sql.ErrNoRows
	}
	return setupDigest(parts)
}

func setupDigest(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// errSetupUnknown: something the routine runs cannot be told in advance.
var errSetupUnknown = errors.New("routine setup cannot be determined")

// ErrSetupScript is why a routine with a script step, its own or in a routine
// it calls, has no setup: the definition names the script's file, and the file
// in the crew's shared folder changes without it.
var ErrSetupScript = fmt.Errorf("%w: a step runs a script file", errSetupUnknown)

// ScheduleSetup digests everything a routine's schedule runs: the definition
// (its pinned version, else the current one), every agent its steps name, in
// any branch, loop or checker, and the same for each routine it calls. "" when
// that cannot be told in advance: an agent or routine that is missing or named
// by an expression. A script step is ErrSetupScript. ranHash is the definition a run started with, "" for the
// one the schedule would run now.
func ScheduleSetup(ctx context.Context, q SetupQuerier, scheduleID, ranHash string) (string, error) {
	var workspaceID, pipelineID, crewID, hash, definition string
	err := q.QueryRowContext(ctx, `SELECT s.workspace_id,p.id,COALESCE(p.author_crew_id,''),
 COALESCE(CASE WHEN s.target_pipeline_version IS NULL THEN p.definition_hash ELSE v.definition_hash END,''),
 COALESCE(CASE WHEN s.target_pipeline_version IS NULL THEN p.definition_json ELSE v.definition_json END,'')
 FROM pipeline_schedules s JOIN pipelines p ON p.id=s.target_pipeline_id AND p.workspace_id=s.workspace_id
 LEFT JOIN pipeline_versions v ON v.pipeline_id=p.id AND v.version=s.target_pipeline_version
 WHERE s.id=?`, scheduleID).Scan(&workspaceID, &pipelineID, &crewID, &hash, &definition)
	if err == nil && ranHash != "" && ranHash != hash {
		hash = ranHash
		err = q.QueryRowContext(ctx, `SELECT definition_json FROM pipeline_versions WHERE pipeline_id=? AND definition_hash=? ORDER BY version DESC LIMIT 1`, pipelineID, ranHash).Scan(&definition)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	w := routineSetup{q: q, workspaceID: workspaceID, routines: map[string]string{}, agents: map[string]string{}}
	if err = w.add(ctx, crewID, hash, definition); err == nil {
		return setupDigest([]any{hash, w.routines, w.agents}) // map keys are sorted
	}
	if errors.Is(err, errSetupUnknown) && !errors.Is(err, ErrSetupScript) {
		return "", nil
	}
	return "", err
}

// savableScheduleSetup is ScheduleSetup for storing: "" for a script step.
func savableScheduleSetup(ctx context.Context, q SetupQuerier, scheduleID string) (string, error) {
	setup, err := ScheduleSetup(ctx, q, scheduleID, "")
	if errors.Is(err, ErrSetupScript) {
		return "", nil
	}
	return setup, err
}

type routineSetup struct {
	q           SetupQuerier
	workspaceID string
	routines    map[string]string // called routine's slug to its definition hash
	agents      map[string]string // crew id and slug to the agent's setup
}

func (w *routineSetup) add(ctx context.Context, crewID, hash, definition string) error {
	var routine calledRoutine
	if hash == "" || json.Unmarshal([]byte(definition), &routine) != nil {
		return errSetupUnknown
	}
	steps := routine.Steps
	if h := routine.Hooks; h != nil {
		steps = appendHooks(steps, h.BeforeAll, h.AfterAll, h.OnFailure)
	}
	return w.steps(ctx, crewID, steps)
}

// calledRoutine is as much of a definition as says which routines it calls.
type calledRoutine struct {
	Steps []Step        `json:"steps"`
	Hooks *RoutineHooks `json:"hooks"`
}

func (r calledRoutine) calls() (slugs []string) {
	steps := append([]Step(nil), r.Steps...)
	if h := r.Hooks; h != nil {
		steps = appendHooks(steps, h.BeforeAll, h.AfterAll, h.OnFailure)
	}
	for len(steps) > 0 {
		step := steps[0]
		steps = steps[1:]
		if step.PipelineSlug != "" {
			slugs = append(slugs, step.PipelineSlug)
		}
		if step.Foreach != nil {
			steps = append(steps, step.Foreach.Steps...)
		}
		if step.Hooks != nil {
			steps = appendHooks(steps, step.Hooks.Before, step.Hooks.After)
		}
	}
	return slugs
}

func appendHooks(steps []Step, hooks ...*Step) []Step {
	for _, hook := range hooks {
		if hook != nil {
			steps = append(steps, *hook)
		}
	}
	return steps
}

func (w *routineSetup) steps(ctx context.Context, crewID string, steps []Step) error {
	for _, step := range steps {
		if step.Type == StepScript || step.Script != nil {
			return ErrSetupScript
		}
		if step.Type == StepAgentRun || step.AgentSlug != "" {
			if err := w.agent(ctx, crewID, step.AgentSlug); err != nil {
				return err
			}
		}
		if step.Outcomes != nil {
			if err := w.agent(ctx, crewID, step.Outcomes.GraderAgentSlug); err != nil {
				return err
			}
		}
		if step.Type == StepCallPipeline || step.PipelineSlug != "" {
			if err := w.routine(ctx, step.PipelineSlug); err != nil {
				return err
			}
		}
		var inner []Step
		if step.Foreach != nil {
			inner = append(inner, step.Foreach.Steps...)
		}
		if step.Hooks != nil {
			inner = appendHooks(inner, step.Hooks.Before, step.Hooks.After)
		}
		if err := w.steps(ctx, crewID, inner); err != nil {
			return err
		}
	}
	return nil
}

func (w *routineSetup) agent(ctx context.Context, crewID, slug string) error {
	key := crewID + "/" + slug
	if _, done := w.agents[key]; done {
		return nil
	}
	var id string
	err := w.q.QueryRowContext(ctx, `SELECT id FROM agents WHERE workspace_id=? AND crew_id=? AND slug=? AND deleted_at IS NULL`, w.workspaceID, crewID, slug).Scan(&id)
	if err == nil {
		w.agents[key], err = AgentSetup(ctx, w.q, w.workspaceID, id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errSetupUnknown
	}
	return err
}

func (w *routineSetup) routine(ctx context.Context, slug string) error {
	if _, done := w.routines[slug]; done {
		return nil
	}
	var crewID, hash, definition string
	err := w.q.QueryRowContext(ctx, `SELECT COALESCE(author_crew_id,''),COALESCE(definition_hash,''),COALESCE(definition_json,'') FROM pipelines WHERE workspace_id=? AND slug=? AND deleted_at IS NULL`, w.workspaceID, slug).Scan(&crewID, &hash, &definition)
	if errors.Is(err, sql.ErrNoRows) {
		return errSetupUnknown
	}
	if err != nil {
		return err
	}
	w.routines[slug] = hash
	return w.add(ctx, crewID, hash, definition)
}

// savedSetup is one stored digest and how to compute it again.
type savedSetup struct {
	id, sum, write string
	now            func() (string, error)
}

// CarrySetups is for a rewrite that keeps the meaning of a crew's agents'
// setup (integrations moving from JSON to tables). It returns what to call
// after the rewrite: a schedule or webhook key whose setup matched before
// matches after it.
func CarrySetups(ctx context.Context, tx *sql.Tx, workspaceID, crewID string) (func() error, error) {
	var saved []savedSetup
	for _, kind := range []struct {
		read, write string
		args        []any
		now         func(id string) (string, error)
	}{
		{`SELECT id,schedule_set_config_sha256 FROM agents WHERE workspace_id=? AND crew_id=? AND deleted_at IS NULL AND schedule_set_config_sha256!=''`,
			`UPDATE agents SET schedule_set_config_sha256=? WHERE id=?`, []any{workspaceID, crewID},
			func(id string) (string, error) { return AgentSetup(ctx, tx, workspaceID, id) }},
		{`SELECT id,webhook_secret_set_config_sha256 FROM agents WHERE workspace_id=? AND crew_id=? AND deleted_at IS NULL AND webhook_secret_set_config_sha256!=''`,
			`UPDATE agents SET webhook_secret_set_config_sha256=? WHERE id=?`, []any{workspaceID, crewID},
			func(id string) (string, error) { return AgentSetup(ctx, tx, workspaceID, id) }},
		{`SELECT id,creator_setup_sha256 FROM pipeline_schedules WHERE workspace_id=? AND deleted_at IS NULL AND creator_kind='human' AND creator_setup_sha256!=''`,
			`UPDATE pipeline_schedules SET creator_setup_sha256=? WHERE id=?`, []any{workspaceID},
			func(id string) (string, error) { return savableScheduleSetup(ctx, tx, id) }},
	} {
		rows, err := tx.QueryContext(ctx, kind.read, kind.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			s := savedSetup{write: kind.write}
			if err = rows.Scan(&s.id, &s.sum); err != nil {
				break
			}
			s.now = func() (string, error) { return kind.now(s.id) }
			saved = append(saved, s)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	matched := saved[:0]
	for _, s := range saved {
		now, err := s.now()
		if err != nil {
			return nil, err
		}
		if now == s.sum {
			matched = append(matched, s)
		}
	}
	return func() error {
		for _, s := range matched {
			now, err := s.now()
			if err == nil {
				_, err = tx.ExecContext(ctx, s.write, now, s.id)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}, nil
}
