package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// crewAgents looks an agent up in the crew it is asked for, as the server does,
// and keeps what each was told and as whose.
type crewAgents struct {
	toldAgents
	f chatIssueFixture
}

func (a *crewAgents) AgentAccess(ctx context.Context, workspace, crew, slug string) (pipeline.AgentAccess, error) {
	out := pipeline.AgentAccess{Hash: "h"}
	err := a.f.h.db.QueryRowContext(ctx, `SELECT a.id,a.name,c.name FROM agents a JOIN crews c ON c.id=a.crew_id
		WHERE a.crew_id=? AND a.slug=? AND a.deleted_at IS NULL AND c.workspace_id=? AND c.deleted_at IS NULL`, crew, slug, workspace).Scan(&out.ID, &out.Name, &out.CrewName)
	if err != nil {
		return out, fmt.Errorf("agent %q in crew %q: %w", slug, crew, err)
	}
	return out, nil
}

func (a *crewAgents) RunStep(ctx context.Context, req pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	req.Prompt = req.AuthorCrewID + "/" + req.AgentSlug + ": " + req.Prompt
	return a.toldAgents.RunStep(ctx, req)
}

// An agent starts a routine from a chat over the route it really uses. The crew of
// each routine, the called one too, is the one stored with it, whatever crew asks.
func TestRoutineAnAgentStartsFromAChatFindsTheAgentsOfItsCrew(t *testing.T) {
	const tell = `{"id":"tell","type":"agent_run","agent_slug":"%s","prompt":"Say {{ inputs.note }}"}`
	call := `,{"id":"call","type":"call_pipeline","pipeline_slug":"inner","inputs":{"note":"{{ inputs.note }}"}}`
	for _, c := range []struct {
		name, crew, agent, more string
		yes                     bool
		heard, refused, role    string
	}{
		{name: "yes", crew: "author-crew", agent: "writer", yes: true, heard: "author-crew/writer: Say zebra"},
		{name: "no", crew: "author-crew", agent: "writer"},
		{name: "calls a routine of another crew", crew: "author-crew", agent: "writer", more: call, yes: true, heard: "author-crew/writer: Say zebra\nother-crew/helper: Say zebra"},
		{name: "an agent of another crew", crew: "author-crew", agent: "helper", refused: "cannot be told who would get it"},
		{name: "for a member", crew: "author-crew", agent: "writer", role: "MEMBER", refused: "Only an owner, admin or manager can agree to send it on"},
		{name: "for a manager", crew: "author-crew", agent: "writer", role: "MANAGER", yes: true, heard: "author-crew/writer: Say zebra"},
		{name: "no crew is stored", agent: "writer", refused: "cannot be told who would get it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newChatIssueFixture(t)
			db := f.h.db
			execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('author-crew',?,'Authors','authors'),('other-crew',?,'Others','others')`, f.workspace, f.workspace)
			execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ag-w',?,'author-crew','Writer','writer'),('ag-h',?,'other-crew','Helper','helper')`, f.workspace, f.workspace)
			routine := func(slug, crew, steps string) {
				execOrFatal(t, db, `INSERT INTO pipelines(id,author_crew_id,workspace_id,slug,name,definition_json,definition_hash) VALUES(?,NULLIF(?,''),?,?,?,?,?)`, "p-"+slug, crew, f.workspace, slug, slug,
					`{"dsl_version":"1.0","name":"`+slug+`","inputs":[{"name":"note","type":"string"}],"steps":[`+steps+`]}`, "h-"+slug)
			}
			routine("inner", "other-crew", fmt.Sprintf(tell, "helper"))
			routine("outer", c.crew, fmt.Sprintf(tell, c.agent)+c.more)
			approveStoredRoutines(t, db)
			role := "OWNER"
			if c.role != "" {
				role = c.role
				execOrFatal(t, db, `UPDATE workspace_members SET role=? WHERE workspace_id=? AND user_id=?`, role, f.workspace, f.user)
				// The person had this role when the agent began, so its run says so.
				execOrFatal(t, db, `UPDATE journal_entries SET payload=json_set(payload,'$.human_authority.member_revision',
 (SELECT access_revision FROM workspace_members WHERE workspace_id=? AND user_id=?)) WHERE trace_id=? AND entry_type='run.started'`, f.workspace, f.user, f.run)
			}
			agents := &crewAgents{f: f}
			h := NewPipelineHandler(db, newTestLogger(), agents, nil)
			h.runTokenSecret = "chat-crew-test-secret"
			h.SetRunStore(pipeline.NewRunStore(db))
			h.SetWaitpointStore(pipeline.NewSQLWaitpointStore(db))

			req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/pipelines/run", jsonBody(map[string]any{
				"workspace_id": f.workspace, "slug": "outer", "invoking_crew_id": f.crew, "invoking_agent_id": f.agent, "source_run_id": f.run,
				"author_crew_id": "author-crew", "inputs": map[string]any{"note": "zebra"}}))
			req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(h.runTokenSecret, f.workspace, f.crew), f.workspace, f.agent, f.run))
			rr := httptest.NewRecorder()
			h.InternalRun(rr, req)
			var res pipeline.RunResult
			if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || rr.Code != http.StatusOK {
				t.Fatalf("%d %s", rr.Code, rr.Body)
			}
			var token, card string
			_ = db.QueryRow(`SELECT w.token,i.body_md FROM pipeline_waitpoints w JOIN inbox_items i ON i.source_id=w.token WHERE w.pipeline_run_id=?`, res.RunID).Scan(&token, &card)
			if heard := agents.heard(); heard != "" {
				t.Fatalf("told before the answer: %q", heard)
			}
			if c.refused != "" {
				if token != "" || res.Status != "FAILED" || !strings.Contains(res.ErrorMessage, c.refused) {
					t.Fatalf("not refused: %s %q", res.Status, res.ErrorMessage)
				}
				// Nothing is left that somebody would have to answer.
				var waits, asks int
				var stored string
				if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM pipeline_waitpoints),(SELECT COUNT(*) FROM inbox_items WHERE kind='waitpoint'),(SELECT status FROM pipeline_runs WHERE id=?)`, res.RunID).Scan(&waits, &asks, &stored); err != nil || waits+asks != 0 || stored != "failed" {
					t.Fatalf("%d waits, %d cards, stored as %q: %v", waits, asks, stored, err)
				}
				return
			}
			if token == "" || !strings.Contains(card, "**`Writer`**, crew `Authors`") || strings.Contains(card, "**`Helper`**, crew `Others`") != (c.more != "") {
				t.Fatalf("%s %q, card %q", res.Status, res.ErrorMessage, card)
			}
			answer := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(fmt.Sprintf(`{"approved":%v}`, c.yes))), f.user, f.workspace, role)
			answer.SetPathValue("token", token)
			rr = httptest.NewRecorder()
			if h.ApproveWaitpoint(rr, answer); rr.Code != http.StatusOK {
				t.Fatalf("answer: %d %s", rr.Code, rr.Body)
			}
			want, status, reason := map[bool]string{true: "completed", false: "failed"}[c.yes], "", ""
			for end := time.Now().Add(20 * time.Second); status != "completed" && status != "failed" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				_ = db.QueryRow(`SELECT status,COALESCE(error_message,'') FROM pipeline_runs WHERE id=?`, res.RunID).Scan(&status, &reason)
			}
			if heard := agents.heard(); status != want || heard != c.heard {
				t.Errorf("%s %q, heard %q; want %s, %q", status, reason, heard, want, c.heard)
			}
		})
	}
}

// slowCrewAgents keeps the first step going until it is let go.
type slowCrewAgents struct {
	*crewAgents
	hold chan struct{}
}

func (a slowCrewAgents) RunStep(ctx context.Context, req pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	if !strings.Contains(req.Prompt, "Get ready") {
		return a.crewAgents.RunStep(ctx, req)
	}
	select {
	case <-a.hold:
		return pipeline.AgentStepResult{Output: "ready"}, nil
	case <-ctx.Done():
		return pipeline.AgentStepResult{}, ctx.Err()
	}
}

// The routine outlives the agent's request and only then comes to the step that
// sends text from the chat. The person's role decides as in a short run, and the
// agent reads the outcome by the id of the run.
func TestLongRoutineFromAChatStillAsksThePerson(t *testing.T) {
	for role, sends := range map[string]bool{"MEMBER": false, "MANAGER": true} {
		t.Run(role, func(t *testing.T) {
			f := newChatIssueFixture(t)
			db := f.h.db
			execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('author-crew',?,'Authors','authors')`, f.workspace)
			execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ag-w',?,'author-crew','Writer','writer')`, f.workspace)
			execOrFatal(t, db, `INSERT INTO pipelines(id,author_crew_id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p-long','author-crew',?,'long','long',?,'h-long')`, f.workspace,
				`{"dsl_version":"1.0","name":"long","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"ready","type":"agent_run","agent_slug":"writer","prompt":"Get ready"},{"id":"tell","type":"agent_run","agent_slug":"writer","prompt":"Say {{ inputs.note }}"}]}`)
			approveStoredRoutines(t, db)
			execOrFatal(t, db, `UPDATE workspace_members SET role=? WHERE workspace_id=? AND user_id=?`, role, f.workspace, f.user)
			execOrFatal(t, db, `UPDATE journal_entries SET payload=json_set(payload,'$.human_authority.member_revision',
 (SELECT access_revision FROM workspace_members WHERE workspace_id=? AND user_id=?)) WHERE trace_id=? AND entry_type='run.started'`, f.workspace, f.user, f.run)
			agents := slowCrewAgents{&crewAgents{f: f}, make(chan struct{})}
			h := NewPipelineHandler(db, newTestLogger(), agents, nil)
			h.runTokenSecret, h.agentAnswerWithin = "chat-crew-test-secret", time.Second
			h.SetRunStore(pipeline.NewRunStore(db))
			h.SetRunRegistry(pipeline.NewRunRegistry())
			waits := pipeline.NewSQLWaitpointStore(db)
			t.Cleanup(waits.Close)
			h.SetWaitpointStore(waits)
			call := func(runID string) (int, pipeline.RunResult) {
				body := map[string]any{"workspace_id": f.workspace, "slug": "long", "invoking_crew_id": f.crew, "invoking_agent_id": f.agent, "source_run_id": f.run, "inputs": map[string]any{"note": "zebra"}}
				if runID != "" {
					body["run_id"] = runID
				}
				req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/pipelines/run", jsonBody(body))
				req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(h.runTokenSecret, f.workspace, f.crew), f.workspace, f.agent, f.run))
				rr := httptest.NewRecorder()
				h.InternalRun(rr, req)
				var res pipeline.RunResult
				if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
					t.Fatalf("%d %s", rr.Code, rr.Body)
				}
				return rr.Code, res
			}
			until := func(id, want string) pipeline.RunResult {
				var res pipeline.RunResult
				for end := time.Now().Add(20 * time.Second); res.Status != want && time.Now().Before(end); {
					_, res = call(id)
				}
				if res.Status != want || res.RunID != id {
					t.Fatalf("%s %s %q, want %s of run %s", res.RunID, res.Status, res.ErrorMessage, want, id)
				}
				return res
			}
			code, first := call("")
			if code != http.StatusAccepted || first.Status != "RUNNING" || first.RunID == "" {
				t.Fatalf("%d %+v", code, first)
			}
			close(agents.hold)
			want, heard := "FAILED", ""
			if sends {
				want, heard = "COMPLETED", "author-crew/writer: Say zebra"
				token := until(first.RunID, "WAITING").WaitpointToken
				if told := agents.heard(); told != "" {
					t.Fatalf("told before the answer: %q", told)
				}
				answer := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"approved":true}`)), f.user, f.workspace, role)
				answer.SetPathValue("token", token)
				rr := httptest.NewRecorder()
				if h.ApproveWaitpoint(rr, answer); rr.Code != http.StatusOK {
					t.Fatalf("answer: %d %s", rr.Code, rr.Body)
				}
			}
			res := until(first.RunID, want)
			if !sends && !strings.Contains(res.ErrorMessage, "Only an owner, admin or manager can agree to send it on") {
				t.Errorf("refused with %q", res.ErrorMessage)
			}
			if _, again := call(""); again.RunID != first.RunID || again.Status != want {
				t.Errorf("repeated: %+v", again)
			}
			if told := agents.heard(); told != heard {
				t.Errorf("told %q, want %q", told, heard)
			}
		})
	}
}
