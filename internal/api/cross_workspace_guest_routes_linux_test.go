package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/restricteddispatch"
	"github.com/crewship-ai/crewship/internal/restrictedpreflight"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
)

// The routes made for guests answer 404 to a full member, the owner included,
// so TestCrossWorkspaceEveryRoute says nothing about them. Here each workspace
// has a guest who may do everything with the things of their own workspace. The
// guest of A sends the exact request that then succeeds for the guest of B.
func TestCrossWorkspaceGuestRoutes(t *testing.T) {
	t.Run("stranger", func(t *testing.T) { sweepGuestRoutes(t, false) })
	t.Run("guest_there", func(t *testing.T) { sweepGuestRoutes(t, true) })
}

func sweepGuestRecipe(tag string) string {
	return `{"dsl_version":"1.0","name":"guest","steps":[{"id":"answer","type":"agent_run","agent_slug":"guestagent-fence-` + tag + `","prompt":"FENCEMARK-` + strings.ToUpper(tag) + `"}]}`
}

func sweepGuestRoutes(t *testing.T, guestThere bool) {
	ensureEncryptionKey(t)
	root := t.TempDir()
	db := sweepDB(t, root)
	store := access.Store{DB: db}
	guest := func(ten *fenceTenant) *fenceTenant {
		g := &fenceTenant{tag: ten.tag, wsID: ten.wsID, userID: "guest-fence-" + ten.tag, ids: ten.ids}
		mustExec(t, db, `INSERT INTO users (id,email) VALUES (?,?)`, g.userID, g.userID+"@example.com")
		g.token = mintTokenFor(t, db, g.userID, "guest"+ten.tag+strings.Repeat("1", 40))
		return g
	}
	join := func(g, host *fenceTenant, rights []access.Right) {
		t.Helper()
		mustExec(t, db, `INSERT INTO workspace_members (id,workspace_id,user_id,role) VALUES (?,?,?,'VIEWER')`, "wm-"+g.userID+"-in-"+host.tag, host.wsID, g.userID)
		m, err := store.Membership(t.Context(), g.userID, host.wsID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Replace(t.Context(), host.userID, g.userID, host.wsID, "restricted", m, rights); err != nil {
			t.Fatal(err)
		}
	}
	guests := map[string]*fenceTenant{}
	files, chats := map[string]string{}, map[string]string{}
	var tenants []*fenceTenant
	for _, tag := range []string{"a", "b"} {
		ten := fenceSeedTenant(t, db, tag)
		sweepSeed(t, db, root, ten)
		tenants = append(tenants, ten)
		mark := "FENCEMARK-" + strings.ToUpper(tag)
		mustExec(t, db, `UPDATE missions SET project_id=?,status='BACKLOG' WHERE id=?`, ten.ids["projectId"], ten.ids["issueId"])
		// Only an issue nobody works on can be deleted.
		mustExec(t, db, `INSERT INTO missions (id,workspace_id,crew_id,lead_agent_id,trace_id,identifier,title,description,status,mission_type,project_id) VALUES (?,?,?,?,?,?,?,?,'BACKLOG','issue',?)`,
			"guestissue-fence-"+tag, ten.wsID, ten.ids["crewId"], ten.ids["agentId"], "guestissue-trace-"+tag, "GUEST-1", mark, mark, ten.ids["projectId"])
		// A routine of its own: publishing refuses one with a schedule or a webhook.
		agent, routine := "guestagent-fence-"+tag, "guestroutine-fence-"+tag
		seedAgentRow(t, db, agent, ten.wsID, ten.ids["crewId"], mark, agent, "AGENT")
		mustExec(t, db, `UPDATE agents SET restricted_execution_profile='responses_text',llm_provider='OPENAI',llm_model='fixture-model' WHERE id=?`, agent)
		key, err := encryption.Encrypt("synthetic-" + mark)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `INSERT INTO credentials (id,workspace_id,name,encrypted_value,type,provider,created_by) VALUES (?,?,?,?,'API_KEY','OPENAI',?)`, "guestkey-fence-"+tag, ten.wsID, mark+" key", key, ten.userID)
		mustExec(t, db, `INSERT INTO agent_credentials (id,agent_id,credential_id,env_var_name) VALUES (?,?,?,'OPENAI_API_KEY')`, "guestgrant-fence-"+tag, agent, "guestkey-fence-"+tag)
		recipe := sweepGuestRecipe(tag)
		mustExec(t, db, `INSERT INTO pipelines (id,workspace_id,slug,name,description,definition_json,definition_hash,author_crew_id,author_agent_id,author_user_id,authored_via,status,head_version) VALUES (?,?,?,?,?,?,?,?,?,?,'user_api','active',1)`,
			routine, ten.wsID, routine, mark, mark, recipe, definitionHashHex([]byte(recipe)), ten.ids["crewId"], agent, ten.userID)
		mustExec(t, db, `INSERT INTO pipeline_versions (id,pipeline_id,version,definition_json,definition_hash,author_type,author_id,authority_fingerprint) VALUES (?,?,1,?,?,'user',?,'legacy-trusted:v1')`, routine+"-v1", routine, recipe, definitionHashHex([]byte(recipe)), ten.userID)
		mustExec(t, db, `UPDATE pipeline_runs SET pipeline_id=?,pipeline_slug=? WHERE id=?`, routine, routine, ten.ids["pipelineRun"])
		mustExec(t, db, `INSERT INTO journal_entries (id,workspace_id,actor_id,entry_type,actor_type,summary,payload) VALUES (?,?,?,'pipeline.run.started','orchestrator','Autonomous run','{}')`, "proof-sweep-"+tag, ten.wsID, ten.ids["pipelineRun"])
		mustExec(t, db, `UPDATE pipeline_runs SET invoking_user_id=NULL WHERE id=?`, ten.ids["pipelineRun"])
		g := guest(ten)
		guests[tag] = g
		var rights []access.Right
		for _, op := range []string{"list", "read", "contribute", "manage", "delete_issues"} {
			rights = append(rights, access.Right{Kind: "project", ID: ten.ids["projectId"], Operation: op})
		}
		mustExec(t, db, `INSERT INTO missions (id,workspace_id,crew_id,delegate_agent_id,lead_agent_id,trace_id,title,description,mission_type,status,project_id) VALUES (?,?,?,?,?,?,?,?,'issue','TODO',?)`,
			"guestwork-fence-"+tag, ten.wsID, ten.ids["crewId"], agent, agent, "guestwork-trace-"+tag, mark, mark, ten.ids["projectId"])
		mustExec(t, db, `INSERT INTO budget_limits (id,workspace_id,scope_kind,scope_id,window,limit_usd,mode) VALUES (?,?,'workspace',?,'month',100,'hard')`, "guestcap-fence-"+tag, ten.wsID, ten.wsID)
		private := "guestprivate-fence-" + tag
		mustExec(t, db, `INSERT INTO pipelines (id,workspace_id,slug,name,definition_json,definition_hash,author_crew_id,status) VALUES (?,?,'private-work',?,?,'fixture-hash',?,'active')`,
			private, ten.wsID, mark, strings.ReplaceAll(privateRoutine, "text-agent", agent), ten.ids["crewId"])
		rights = append(rights, access.Right{Kind: "routine", ID: private, Operation: "run"})
		for _, op := range []string{"view", "edit", "results", "publish"} {
			rights = append(rights, access.Right{Kind: "routine", ID: routine, Operation: op})
		}
		for _, op := range []string{"run", "chat"} {
			rights = append(rights, access.Right{Kind: "agent", ID: agent, Operation: op})
		}
		join(g, ten, rights)
		chats[tag] = "guestchat-fence-" + tag
		mustExec(t, db, `INSERT INTO chats (id,workspace_id,agent_id,created_by,visibility) VALUES (?,?,?,?,'private')`, chats[tag], ten.wsID, agent, g.userID)
		handle, _, err := store.Admit(t.Context(), g.userID, ten.wsID, agent, chats[tag], "", nil)
		if err != nil {
			t.Fatal(err)
		}
		v, err := store.SaveFile(t.Context(), handle, mark+".txt", []byte(mark))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteAttempt(t.Context(), handle); err != nil {
			t.Fatal(err)
		}
		files[tag] = v.ID
	}
	caller, owner := guests["a"], guests["b"]
	if guestThere {
		join(caller, tenants[1], nil)
	}
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{})
	defer writer.Close()
	runner := &restricteddispatch.TextRunner{Authority: restricteddispatch.Authority{Store: store}, MaxOutputTokens: 128}
	starts := map[string]int{}
	runner.StartSession = func(ctx context.Context, handle string) (restricteddispatch.TextSession, error) {
		attempt, err := store.Resolve(ctx, handle)
		if err != nil {
			return nil, err
		}
		starts[attempt.Principal]++
		done := make(chan struct{})
		close(done)
		return &fixtureTextSession{"{\"type\":\"text\",\"text\":\"FENCEMARK-B\"}\n{\"type\":\"done\"}\n", done}, nil
	}
	workflow, err := restrictedworkflow.New(db, runner)
	if err != nil {
		t.Fatal(err)
	}
	workflow.SourceChecker = restrictedpreflight.CheckSource
	defer workflow.Close()
	r := sweepRouter(t, db, root, WithJournal(writer), WithRestrictedTextRunner(runner))
	r.SetRestrictedWorkflow(workflow)

	sent := 0
	do := func(who *fenceTenant, ws, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1"+path+"?workspace_id="+ws, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+who.token)
		sent++
		req.Header.Set("Idempotency-Key", fmt.Sprintf("guest-sweep-%d", sent))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	// step sends the request as the guest of A, in every mix of workspace in
	// the address and in the query, and then as the guest it belongs to.
	step := func(method, path, body string) map[string]any {
		t.Helper()
		before := sweepSnapshot(t, db, "b")
		tried := map[string]bool{}
		for _, inPath := range []string{caller.wsID, owner.wsID} {
			for _, inQuery := range []string{caller.wsID, owner.wsID} {
				address := strings.Replace(path, "$WS", inPath, 1)
				if tried[inQuery+address] {
					continue
				}
				tried[inQuery+address] = true
				rr := do(caller, inQuery, method, address, body)
				if (rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden) || strings.Contains(strings.ToUpper(rr.Body.String()), "FENCEMARK-B") {
					t.Errorf("guest of another workspace: %s %s query=%s: %d %s", method, address, inQuery, rr.Code, fenceTrim(rr.Body.String()))
				}
			}
		}
		for table, rows := range sweepSnapshot(t, db, "b") {
			if rows != before[table] {
				t.Errorf("%s %s changed %s\n- %s\n+ %s", method, path, table, fenceTrim(before[table]), fenceTrim(rows))
			}
		}
		rr := do(owner, owner.wsID, method, strings.Replace(path, "$WS", owner.wsID, 1), body)
		if rr.Code/100 != 2 {
			t.Errorf("own guest: %s %s: %d %s", method, path, rr.Code, fenceTrim(rr.Body.String()))
		}
		out := map[string]any{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}
	text := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	project := "/workspaces/$WS/restricted-projects/" + owner.ids["projectId"]
	p := step("GET", project, "")
	step("PUT", project, text(map[string]any{"name": "FENCEMARK-B", "description": "d", "version": p["version"]}))
	step("GET", project+"/milestones", "")
	m := step("POST", project+"/milestones", `{"name":"FENCEMARK-B","description":"d","target_date":"2027-01-01","status":"active"}`)
	milestone := fmt.Sprintf("%s/milestones/%v", project, m["id"])
	m = step("GET", milestone, "")
	m = step("PUT", milestone, text(map[string]any{"name": "FENCEMARK-B", "description": "d", "target_date": "2027-01-02", "status": "active", "position": m["position"], "version": m["version"]}))
	step("DELETE", milestone, text(map[string]any{"version": m["version"]}))

	issue := "/workspaces/$WS/restricted-issues/" + owner.ids["issueId"]
	step("GET", issue, "")
	step("PATCH", issue, `{"status":"TODO"}`)
	step("GET", issue+"/comments", "")
	step("POST", issue+"/comments", text(map[string]any{"project_id": owner.ids["projectId"], "body": "FENCEMARK-B"}))
	idle := "/workspaces/$WS/restricted-issues/guestissue-fence-b"
	d := step("GET", idle+"/deletion", "")
	step("DELETE", idle, text(map[string]any{"project_id": d["project_id"], "version": d["version"], "confirm": true}))

	routine := "/workspaces/$WS/restricted-routine-library/guestroutine-fence-b"
	step("GET", routine, "")
	step("GET", routine+"/runs", "")
	step("GET", routine+"/runs/"+owner.ids["pipelineRun"], "")
	draft := step("GET", routine+"/draft", "")
	saved := map[string]any{"name": "FENCEMARK-B", "description": "d", "definition": json.RawMessage(sweepGuestRecipe("b"))}
	for _, k := range []string{"draft_id", "revision", "base_revision"} {
		saved[k] = draft[k]
	}
	step("PUT", routine+"/draft", text(saved))
	now := do(owner, owner.wsID, "GET", strings.Replace(routine, "$WS", owner.wsID, 1)+"/draft", "")
	if err := json.Unmarshal(now.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	reference := text(map[string]any{"draft_id": draft["draft_id"], "revision": draft["revision"], "base_revision": draft["base_revision"]})
	step("POST", routine+"/draft/validate", reference)
	step("POST", routine+"/draft/publish", reference)
	step("POST", routine+"/unpublish", "")

	chat := "/chats/" + chats["b"]
	running, ok := r.restrictedRuns.begin(restrictedRunKey{owner.wsID, chats["b"], owner.userID}, func(error) {})
	if !ok {
		t.Fatal("a run is already registered")
	}
	close(running.done)
	step("POST", chat+"/restricted-run/stop", "")
	delete(r.restrictedRuns.runs, restrictedRunKey{owner.wsID, chats["b"], owner.userID})
	step("GET", chat+"/restricted-files", "")
	step("GET", chat+"/restricted-files/"+files["b"]+"/download", "")
	note := step("POST", chat+"/restricted-memory", `{"content":"FENCEMARK-B"}`)
	step("GET", chat+"/restricted-context", "")
	step("DELETE", fmt.Sprintf("%s/restricted-memory/%v", chat, note["id"]), "")
	// Project files are offered to the native profile only.
	mustExec(t, db, `UPDATE agents SET restricted_execution_profile='native_api_key' WHERE id LIKE 'guestagent-fence-%'`)
	step("GET", chat+"/project-input-options", "")
	mustExec(t, db, `UPDATE agents SET restricted_execution_profile='responses_text' WHERE id LIKE 'guestagent-fence-%'`)

	// The routes that start work, with a model that answers at once.
	step("POST", chat+"/restricted-run", `{"content":"FENCEMARK-B"}`)
	cli := step("POST", "/agents/guestagent-fence-b/restricted-cli-chats", `{}`)
	// A full member of the same workspace may not run in the guest's chat either.
	direct, begun := fmt.Sprintf("/chats/%v/restricted-cli-run", cli["id"]), len(starts)
	if rr := do(tenants[1], owner.wsID, "POST", direct, `{"content":"FENCEMARK-B"}`); rr.Code != http.StatusForbidden && rr.Code != http.StatusNotFound || len(starts) != begun {
		t.Errorf("a full member in the guest's chat: %d %s, runs of %d people", rr.Code, fenceTrim(rr.Body.String()), len(starts))
	}
	step("POST", direct, `{"content":"FENCEMARK-B"}`)
	run := step("POST", "/workspaces/$WS/issues/guestwork-fence-b/private-preflight", `{"agent_id":"guestagent-fence-b","routine_slug":"private-work"}`)
	step("GET", fmt.Sprintf("/workspaces/$WS/restricted-routine-runs/%v", run["run_id"]), "")
	if starts[caller.userID] != 0 {
		t.Errorf("the guest of the other workspace started %d runs", starts[caller.userID])
	}
}
