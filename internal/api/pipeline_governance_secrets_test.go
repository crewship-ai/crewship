package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

type secretScriptRunner struct{ got []string }

func (r *secretScriptRunner) RunScript(_ context.Context, req pipeline.ScriptRunRequest) (pipeline.ScriptRunResult, error) {
	r.got = append(r.got, req.Env["V"])
	return pipeline.ScriptRunResult{Stdout: "said " + req.Env["V"]}, nil
}

// An agent's routine that hands a credential to a script waits for a person,
// and the script gets nothing before that.
func TestGovernance_SecretInScript_WaitsForApproval(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	runner := &secretScriptRunner{}
	h.SetRunner(fenceNoopRunner{})
	h.SetScriptRunner(runner)
	crew := seedCrewRow(t, h.db, "crew_secret", ws, "Eng", "eng")
	for _, name := range []string{"FIRST_KEY", "SECOND_KEY"} {
		sealed, err := encryption.Encrypt("value of " + name)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, h.db, `INSERT INTO credentials (id, workspace_id, name, type, status, encrypted_value, created_by) VALUES (?,?,?,'SECRET','ACTIVE',?,?)`, name, ws, name, sealed, user)
	}
	def := func(key string) string {
		return `{"dsl_version":"1.0","name":"r","steps":[{"id":"s","type":"script","script":{"path":"scripts/x.sh","env":{"V":"{{ secrets.name.` + key + ` }}"}}}]}`
	}
	call := func(handler http.HandlerFunc, slug, caller, role, body string) *httptest.ResponseRecorder {
		req := withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(body)), caller, ws, role)
		req.SetPathValue("slug", slug)
		rr := httptest.NewRecorder()
		handler(rr, req)
		return rr
	}
	run := func(slug string) *httptest.ResponseRecorder { return call(h.Run, slug, user, "OWNER", `{}`) }
	for _, id := range []string{"inside", "outside"} {
		mustExec(t, h.db, `INSERT INTO users(id,email) VALUES(?,?)`, id, id+"@example.test")
		mustExec(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MANAGER')`, "m-"+id, ws, id)
	}
	mustExec(t, h.db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('cm','crew_secret','inside')`)

	if rr := doInternalSave(t, h, internalSaveBody(t, ws, "with-key", crew, def("FIRST_KEY"))); rr.Code != http.StatusCreated {
		t.Fatalf("save: %d %s", rr.Code, rr.Body.String())
	}
	if got := routineStatus(t, h, ws, "with-key"); got != "proposed" {
		t.Fatalf("status = %s, want proposed", got)
	}
	if got := h.riskReasonsForRoutine(t.Context(), ws, "with-key"); len(got) != 1 || got[0] != "secret_reference:name.FIRST_KEY" {
		t.Errorf("the reviewer is told %q", got)
	}
	if rr := run("with-key"); rr.Code != http.StatusConflict || len(runner.got) != 0 {
		t.Fatalf("before approval: %d, script got %q", rr.Code, runner.got)
	}
	// Nor through a routine of its own that needs no approval.
	const calls = `{"dsl_version":"1.0","name":"c","steps":[{"id":"c","type":"call_pipeline","pipeline_slug":"with-key"}]}`
	if rr := doInternalSave(t, h, internalSaveBody(t, ws, "caller", crew, calls)); rr.Code != http.StatusCreated {
		t.Fatalf("save the caller: %d %s", rr.Code, rr.Body.String())
	}
	if rr := run("caller"); !strings.Contains(rr.Body.String(), "FAILED") || len(runner.got) != 0 {
		t.Fatalf("called before approval: %d %s, script got %q", rr.Code, rr.Body.String(), runner.got)
	}

	if rr := call(h.Approve, "with-key", "outside", "MANAGER", `{}`); rr.Code != http.StatusForbidden || routineStatus(t, h, ws, "with-key") != "proposed" {
		t.Fatalf("approval by a manager outside the crew: %d %s", rr.Code, rr.Body.String())
	}
	if rr := call(h.Approve, "with-key", "inside", "MANAGER", `{}`); rr.Code != http.StatusOK {
		t.Fatalf("approval by a manager of the crew: %d %s", rr.Code, rr.Body.String())
	}
	rr := run("with-key")
	if rr.Code != http.StatusOK || len(runner.got) != 1 || runner.got[0] != "value of FIRST_KEY" {
		t.Fatalf("after approval: %d, script got %q", rr.Code, runner.got)
	}
	var stored int
	if err := h.db.QueryRow(`SELECT (SELECT COUNT(*) FROM pipeline_runs WHERE COALESCE(output,'')||COALESCE(step_outputs_json,'') LIKE '%value of%')
		+ (SELECT COUNT(*) FROM pipeline_run_step_outputs WHERE output LIKE '%value of%')
		+ (SELECT COUNT(*) FROM journal_entries WHERE summary||COALESCE(payload,'') LIKE '%value of%')`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rr.Body.String(), "value of") || !strings.Contains(rr.Body.String(), "REDACTED") || stored != 0 {
		t.Errorf("the value shows in the output (%d stored): %s", stored, rr.Body.String())
	}

	bundle := `{"format":"crewship-pipeline-bundle/v1","pipeline":{"slug":"brought","name":"r","definition":` + def("FIRST_KEY") + `},"author_crew_id":"` + crew + `"}`
	if rr := call(h.ImportPipeline, "", "outside", "MANAGER", bundle); rr.Code != http.StatusForbidden {
		t.Errorf("import by a manager outside the crew: %d %s", rr.Code, rr.Body.String())
	}
	if rr := call(h.ImportPipeline, "", "inside", "MANAGER", bundle); rr.Code != http.StatusCreated {
		t.Errorf("import by a manager of the crew: %d %s", rr.Code, rr.Body.String())
	}

	// A save of the live routine by someone who could not have approved it is
	// refused, whichever crew it names, and the live version keeps running. One
	// who could keeps it live while it names the same credential.
	other := seedCrewRow(t, h.db, "crew_other", ws, "Other", "other")
	mustExec(t, h.db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('co',?,'outside')`, other)
	secret := []byte("0123456789abcdef0123456789abcdef")
	h.SetSaveTokenSecret(secret)
	const noSecret = `{"dsl_version":"1.0","name":"r","steps":[{"id":"s","type":"script","script":{"path":"scripts/x.sh"}}]}`
	for _, step := range []struct {
		caller, crew, def string
		code              int
		want              string
	}{
		{"outside", crew, def("FIRST_KEY"), http.StatusForbidden, "active"},
		{"outside", other, def("FIRST_KEY"), http.StatusForbidden, "active"},
		{"outside", "", def("FIRST_KEY"), http.StatusForbidden, "active"},
		{"outside", crew, def("SECOND_KEY"), http.StatusForbidden, "active"},
		{"outside", crew, noSecret, http.StatusForbidden, "active"},
		{"inside", crew, def("FIRST_KEY"), http.StatusCreated, "active"},
		{"inside", "", def("FIRST_KEY"), http.StatusCreated, "active"},
		{"inside", crew, def("SECOND_KEY"), http.StatusCreated, "proposed"},
	} {
		mustExec(t, h.db, `UPDATE pipelines SET status='active', definition_json=?, author_crew_id=? WHERE slug='with-key'`, def("FIRST_KEY"), crew)
		token := signSaveToken(secret, ws, definitionHashHex([]byte(step.def)), step.caller, time.Now())
		body := `{"slug":"with-key","name":"r","definition":` + step.def + `,"author_crew_id":"` + step.crew + `","save_token":"` + token + `"}`
		if rr := call(h.Save, "", step.caller, "MANAGER", body); rr.Code != step.code {
			t.Errorf("save by %s naming %q: %d %s, want %d", step.caller, step.crew, rr.Code, rr.Body.String(), step.code)
		}
		if got := routineStatus(t, h, ws, "with-key"); got != step.want {
			t.Errorf("after %s naming %q: %s, want %s", step.caller, step.crew, got, step.want)
		}
		if step.code == http.StatusForbidden {
			var kept string
			if err := h.db.QueryRow(`SELECT definition_json FROM pipelines WHERE slug='with-key'`).Scan(&kept); err != nil || kept != def("FIRST_KEY") {
				t.Errorf("a refused save changed the live routine: %v %s", err, kept)
			}
		}
	}
	mustExec(t, h.db, `UPDATE pipelines SET status='active', definition_json=?, author_crew_id=? WHERE slug='with-key'`, def("FIRST_KEY"), crew)
	over := `{"format":"crewship-pipeline-bundle/v1","pipeline":{"slug":"with-key","name":"r","definition":` + noSecret + `},"author_crew_id":"` + other + `"}`
	if rr := call(h.ImportPipeline, "", "outside", "MANAGER", over); rr.Code != http.StatusForbidden {
		t.Errorf("import over the live routine: %d %s", rr.Code, rr.Body.String())
	}
}

type promptRunner struct{ prompts []string }

func (r *promptRunner) RunStep(_ context.Context, req pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	r.prompts = append(r.prompts, req.Prompt)
	return pipeline.AgentStepResult{Output: "ok"}, nil
}

// What is put in after the approval, a step's override or an input, is text: a
// reference inside it brings no credential to an agent or a script.
func TestGovernance_SecretReferenceInOverrideOrInput_IsNotResolved(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	agent, script := &promptRunner{}, &secretScriptRunner{}
	h.SetRunner(agent)
	h.SetScriptRunner(script)
	crew := seedCrewRow(t, h.db, "crew_text", ws, "Eng", "eng")
	mustExec(t, h.db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('a1',?,?,'A','writer')`, crew, ws)
	sealed, err := encryption.Encrypt("value of KEY")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, h.db, `INSERT INTO credentials (id, workspace_id, name, type, status, encrypted_value, created_by) VALUES ('k',?,'KEY','SECRET','ACTIVE',?,?)`, ws, sealed, user)
	const ref = `{{ secrets.name.KEY }} {{ secrets.SECRET }}`
	const def = `{"dsl_version":"1.0","name":"t","inputs":[{"name":"x","type":"string"}],"steps":[
		{"id":"w","type":"agent_run","agent_slug":"writer","prompt":"authored"},
		{"id":"s","type":"script","script":{"path":"scripts/x.sh","env":{"V":"{{ inputs.x }}"}}}]}`
	const parent = `{"dsl_version":"1.0","name":"p","steps":[{"id":"c","type":"call_pipeline","pipeline_slug":"text","inputs":{"x":"` + ref + `"}}]}`
	for slug, d := range map[string]string{"text": def, "parent": parent} {
		mustExec(t, h.db, `INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,author_crew_id,status) VALUES(?,?,?,?,'1.0',?,?,?,'active')`, slug, ws, slug, slug, d, definitionHashHex([]byte(d)), crew)
	}
	send := func(handler http.HandlerFunc, slug, body string) *httptest.ResponseRecorder {
		req := withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(body)), user, ws, "OWNER")
		req.SetPathValue("slug", slug)
		req.SetPathValue("stepId", "w")
		rr := httptest.NewRecorder()
		handler(rr, req)
		return rr
	}
	if rr := send(h.SetStepOverride, "text", `{"prompt":"replaced `+ref+`"}`); rr.Code != http.StatusOK {
		t.Fatalf("override: %d %s", rr.Code, rr.Body.String())
	}
	for slug, body := range map[string]string{"text": `{"inputs":{"x":"` + ref + `"}}`, "parent": `{}`} {
		agent.prompts, script.got = nil, nil
		if rr := send(h.Run, slug, body); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "FAILED") {
			t.Fatalf("run %s: %d %s", slug, rr.Code, rr.Body.String())
		}
		// A called routine runs as authored, without its step overrides.
		if len(agent.prompts) != 1 || strings.Contains(agent.prompts[0], "replaced") != (slug == "text") || len(script.got) != 1 {
			t.Fatalf("%s: the steps did not run as expected: %q %q", slug, agent.prompts, script.got)
		}
		if got := strings.Join(append(agent.prompts, script.got...), "\n"); strings.Contains(got, "value of") {
			t.Errorf("%s: a credential was put into text: %q", slug, got)
		}
	}
}

// When the routine as it stands cannot be read, nobody knows which secrets it
// uses: a save or an import stops instead of treating the routine as new.
func TestGovernance_UnknownCurrentRoutineStopsSaveAndImport(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	crew := seedCrewRow(t, h.db, "crew_unknown", ws, "Eng", "eng")
	mustExec(t, h.db, `INSERT INTO users(id,email) VALUES('mgr','mgr@example.test')`)
	mustExec(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-mgr',?,'mgr','MANAGER')`, ws)
	mustExec(t, h.db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('cm-mgr',?,'mgr')`, crew)
	const damaged = `{"steps":`
	mustExec(t, h.db, `INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,author_crew_id,status) VALUES('p1',?,'r','r','1.0',?,'x',?,'active')`, ws, damaged, crew)
	secret := []byte("0123456789abcdef0123456789abcdef")
	h.SetSaveTokenSecret(secret)
	const def = `{"dsl_version":"1.0","name":"r","steps":[{"id":"s","type":"script","script":{"path":"scripts/x.sh"}}]}`
	send := func(handler http.HandlerFunc, caller, role, body string) int {
		rr := httptest.NewRecorder()
		handler(rr, withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(body)), caller, ws, role))
		return rr.Code
	}
	save := func(caller string) string {
		return `{"slug":"r","name":"r","definition":` + def + `,"author_crew_id":"` + crew + `","save_token":"` + signSaveToken(secret, ws, definitionHashHex([]byte(def)), caller, time.Now()) + `"}`
	}
	bundle := `{"format":"crewship-pipeline-bundle/v1","pipeline":{"slug":"r","name":"r","definition":` + def + `},"author_crew_id":"` + crew + `"}`
	stored := func() (got string) {
		if err := h.db.QueryRow(`SELECT definition_json FROM pipelines WHERE id='p1'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if code := send(h.Save, "mgr", "MANAGER", save("mgr")); code != http.StatusConflict || stored() != damaged {
		t.Errorf("save over a damaged routine: %d %s", code, stored())
	}
	if code := send(h.ImportPipeline, "mgr", "MANAGER", bundle); code != http.StatusConflict || stored() != damaged {
		t.Errorf("import over a damaged routine: %d %s", code, stored())
	}
	failed, cancel := context.WithCancel(t.Context())
	cancel()
	if live, _, err := h.currentRiskProfile(failed, ws, "r"); err == nil || live != nil {
		t.Errorf("a failed read answers %v, %v; it must be an error", live, err)
	}
	if live, _, err := h.currentRiskProfile(t.Context(), ws, "none"); err != nil || live != nil {
		t.Errorf("a routine that does not exist: %v, %v", live, err)
	}
	if code := send(h.Save, user, "OWNER", save(user)); code != http.StatusCreated || stored() != def {
		t.Errorf("an owner replaces it: %d %s", code, stored())
	}
	var audited int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='routine.unreadable_replaced' AND entity_id='p1' AND user_id=?`, user).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("the repair has %d audit records, %v", audited, err)
	}
}
