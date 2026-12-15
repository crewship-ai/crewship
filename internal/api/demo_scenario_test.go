package api

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/backupplan"

	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

func TestDemoScenarioAuthority(t *testing.T) {
	f := newInstanceFixture(t)
	env := map[string]string{"CREWSHIP_ENV": "dev", "CREWSHIP_DEMO_SCENARIOS": "1", "CREWSHIP_DEMO_WORKSPACE_ID": "ws-old"}
	configure := func() {
		t.Helper()
		var err error
		f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithDemoScenarioEnvironment(func(k string) string { return env[k] }))
		if err != nil {
			t.Fatal(err)
		}
	}
	path := demoScenarioPath + "?workspace_id=ws-old"
	const valid = `{"key":"custom","version":1}`
	for _, tc := range []struct{ k, v string }{{"CREWSHIP_ENV", ""}, {"CREWSHIP_ENV", "production"}, {"CREWSHIP_ENV", "staging"}, {"CREWSHIP_DEMO_SCENARIOS", "0"}, {"CREWSHIP_DEMO_WORKSPACE_ID", ""}} {
		old := env[tc.k]
		env[tc.k] = tc.v
		configure()
		wantCode(t, f.do(f.boss, http.MethodPost, path, valid), 404, tc.k+"="+tc.v)
		env[tc.k] = old
	}
	configure()
	wantCode(t, f.do(f.wsAdmin, "POST", path, valid), 403, "workspace admin")
	carol := mintTokenFor(t, f.db, "carol", "scenarioauthoritycarol000000000")
	wantCode(t, f.do(carol, "POST", demoScenarioPath+"?workspace_id=ws-new", valid), 404, "owner of another workspace")
	for _, body := range []string{`{"key":"custom","version":3}`, `{"key":"digest","version":2}`, `{"key":"custom","version":1,"actor":"boss"}`, valid + valid, `{"key":"unknown","version":1}`} {
		wantCode(t, f.do(f.boss, "POST", path, body), 400, "invalid scenario input")
	}
	for _, tc := range []struct {
		scopes, key string
		want        int
	}{
		{`["workspace:admin"]`, "custom", 200},
		{`["agents:write"]`, "custom", 403},
		{`["workspace:admin"]`, "system_notice", 403},
		{`["instance:admin","workspace:admin"]`, "system_notice", 200},
	} {
		if _, err := f.db.Exec("UPDATE cli_tokens SET scopes=? WHERE user_id='boss'", tc.scopes); err != nil {
			t.Fatal(err)
		}
		wantCode(t, f.do(f.boss, "POST", path, `{"key":"`+tc.key+`","version":1}`), tc.want, tc.scopes)
	}
	env["CREWSHIP_DEMO_WORKSPACE_ID"] = "ws-new"
	configure()
	wantCode(t, f.do(carol, "POST", demoScenarioPath+"?workspace_id=ws-new", `{"key":"backup_incident","version":1}`), 403, "instance scenario requires instance administrator")
	wantCode(t, f.do(carol, "POST", demoScenarioPath+"?workspace_id=ws-new", valid), 200, "owner scenario")
}

func TestDemoGateDecisions(t *testing.T) {
	f := newInstanceFixture(t)
	path := demoScenarioPath + "?workspace_id=ws-old"
	// Build a router that actually registered the gated operation.
	var err error
	f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), func(r *Router) { r.demoWorkspace = "ws-old" })
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"destructive_op", "cost_threshold", "target_environment", "custom"} {
		body := `{"key":"` + key + `","version":1}`
		id := ""
		for _, status := range []string{"CREATED", "EXISTING"} {
			resp := f.do(f.boss, "POST", path, body)
			var v struct{ Status, ID string }
			if err := json.Unmarshal(resp.Body.Bytes(), &v); err != nil || resp.Code != 200 || v.ID == "" || v.Status != status || (id != "" && id != v.ID) {
				t.Fatalf("%s: %s", key, resp.Body.String())
			}
			id = v.ID
		}
		if key == "target_environment" {
			if _, err := f.db.Exec("UPDATE approvals_queue SET timeout_at='2000-01-01T00:00:00Z' WHERE id=?", id); err != nil {
				t.Fatal(err)
			}
			resp := f.do(f.boss, "POST", path, body)
			var got struct{ Status, ID string }
			if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil || got.Status != "MISSING" || got.ID != "" {
				t.Fatalf("expired review: %s", resp.Body.String())
			}
			continue
		}
		decision, want := "approved", "published"
		if key == "destructive_op" {
			want = "retired"
		}
		if key == "custom" {
			decision, want = "denied", "rejected"
		}
		wantCode(t, f.do(f.boss, "POST", "/api/v1/approvals/"+id+"/decide?workspace_id=ws-old", `{"status":"`+decision+`"}`), 200, key)
		var state string
		if err := f.db.QueryRow("SELECT state FROM demo_release_samples WHERE approval_id=? AND scenario=?", id, key).Scan(&state); err != nil || state != want {
			t.Fatalf("%s state %q, err %v", key, state, err)
		}
	}
}

func TestDemoMemoryProposal(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	seedCrewRow(t, db, "crew-demo-memory", ws, "Engineering", "engineering")
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{FlushSize: 1})
	defer writer.Close()
	ctx := t.Context()
	for range 2 {
		if _, err := writer.Emit(ctx, journal.Entry{WorkspaceID: ws, CrewID: "crew-demo-memory", Type: journal.EntryMissionStatus, ActorType: journal.ActorUser, ActorID: owner, Summary: "Issue entered review"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	worker := consolidate.Consolidator{DB: db, Journal: writer, Logger: newTestLogger()}
	root := t.TempDir()
	id, created, err := worker.EnsureDemoHandoffProposal(ctx, ws, root)
	if err != nil || !created || id == "" {
		t.Fatalf("create %q %v %v", id, created, err)
	}
	var source, path string
	if err = db.QueryRow("SELECT p.id,p.proposal_path FROM memory_proposals p JOIN inbox_items i ON i.source_id=p.id WHERE i.id=?", id).Scan(&source, &path); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if got, _, err := worker.EnsureDemoHandoffProposal(ctx, ws, root); err != nil || got != "" {
		t.Fatalf("absent pending file %q %v", got, err)
	}
	if err = os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	result, err := consolidate.ApproveProposal(ctx, db, writer, newTestLogger(), source, owner, consolidate.ApprovalOptions{StorageRoot: root})
	if err != nil || result.RulesMerged != 1 {
		t.Fatalf("approval %+v %v", result, err)
	}
	if got, created, err := worker.EnsureDemoHandoffProposal(ctx, ws, root); err != nil || created || got != id {
		t.Fatalf("approved history %q %v %v", got, created, err)
	}
}

func TestDemoSchedules(t *testing.T) {
	f := newInstanceFixture(t)
	var err error
	f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), func(r *Router) { r.demoWorkspace = "ws-old" })
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"missed_schedule", "paused_schedule"} {
		var id string
		store := pipeline.NewStore(f.db)
		sched := pipeline.NewPipelineScheduler(pipeline.NewScheduleStore(f.db), store, pipeline.NewExecutor(store, pipeline.NewResolver(f.db), nil, f.r.Journal()), newTestLogger())
		for _, wantCreated := range []bool{true, false} {
			got, created, err := sched.EnsureDemoSchedule(inbox.WithInternalDelivery(t.Context()), "ws-old", "boss", key)
			if err != nil || created != wantCreated || got == "" || id != "" && id != got {
				t.Fatalf("%s: id=%q created=%v err=%v", key, got, created, err)
			}
			id = got
		}
		resp := f.do(f.boss, "POST", demoScenarioPath+"?workspace_id=ws-old", `{"key":"`+key+`","version":1}`)
		var replay struct{ Status, ID string }
		if err := json.Unmarshal(resp.Body.Bytes(), &replay); err != nil || replay.Status != "EXISTING" || replay.ID != id {
			t.Fatalf("HTTP replay: %s", resp.Body.String())
		}
		var reason string
		var failures, missed int
		err = f.db.QueryRow(`SELECT COALESCE(s.disabled_reason,''),s.consecutive_failures,s.last_missed_count FROM pipeline_schedules s JOIN inbox_items i ON s.id=json_extract(i.payload_json,'$.schedule_id') WHERE i.id=? AND s.workspace_id='ws-old'`, id).Scan(&reason, &failures, &missed)
		if err != nil || key == "paused_schedule" && (reason != "circuit_breaker" || failures != 2) || key == "missed_schedule" && missed < 2 {
			t.Fatalf("%s: reason=%s failures=%d missed=%d err=%v", key, reason, failures, missed, err)
		}
	}
}

func TestDemoSystemNotice(t *testing.T) {
	f := newInstanceFixture(t)
	seedInstanceUser(t, f.db, "demo-admin", "demo@crewship.ai", "ws-old", "OWNER")
	mustExec(t, f.db, `UPDATE users SET instance_role='ADMIN' WHERE id='demo-admin'`)
	var err error
	f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), func(r *Router) { r.demoWorkspace = "ws-old" })
	if err != nil {
		t.Fatal(err)
	}
	post := func(want string) string {
		t.Helper()
		resp := f.do(f.boss, "POST", demoScenarioPath+"?workspace_id=ws-old", `{"key":"system_notice","version":1}`)
		var result struct{ Status, ID string }
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || result.Status != want {
			t.Fatalf("expected %s, got %s", want, resp.Body.String())
		}
		return result.ID
	}
	// Another workspace and another instance administrator stay on the
	// instance; the demo account is still the only recipient.
	mustExec(t, f.db, `UPDATE users SET instance_role='ADMIN' WHERE id='wsadmin'`)
	mustExec(t, f.db, `UPDATE users SET instance_role=NULL WHERE id='demo-admin'`)
	post("MISSING")
	if f.audited("audit.workspace_verified") {
		t.Fatal("verification recorded without an administrating demo account")
	}
	mustExec(t, f.db, `UPDATE users SET instance_role='ADMIN' WHERE id='demo-admin'`)
	first := post("CREATED")
	if first == "" || post("EXISTING") != first || !f.audited("audit.workspace_verified") {
		t.Fatal("missing stable verification receipt")
	}
	var evidence int
	if err := f.db.QueryRow(`SELECT count(*) FROM inbox_items i JOIN instance_audit_logs a ON a.id=json_extract(i.payload_json,'$.verification_id') WHERE i.id=? AND i.target_user_id='demo-admin' AND a.user_id='boss' AND a.target_workspace_id=i.workspace_id AND json_extract(a.metadata,'$.verified_entries')>0`, first).Scan(&evidence); err != nil || evidence != 1 {
		t.Fatalf("evidence %d, %v", evidence, err)
	}
	assertOnlyDemoAdminInbox(t, f)
}

// assertOnlyDemoAdminInbox fails when an instance demo scenario reached any
// account other than the demo administrator.
func assertOnlyDemoAdminInbox(t *testing.T, f *instanceFixture) {
	t.Helper()
	var others int
	if err := f.db.QueryRow(`SELECT count(*) FROM inbox_items WHERE target_user_id IS NULL OR target_user_id<>'demo-admin'`).Scan(&others); err != nil || others != 0 {
		t.Fatalf("demo scenario reached %d other recipients: %v", others, err)
	}
}

func TestDemoAutomationFailure(t *testing.T) {
	f := newInstanceFixture(t)
	ws := "ws-old"
	f.r.demoWorkspace = ws
	seedCrewRow(t, f.db, "demo-engineers", ws, "Engineering", "engineering")
	ctx := t.Context()
	w := journal.NewWriter(f.db, newTestLogger(), journal.WriterOptions{FlushSize: 1})
	defer w.Close()
	f.r.journal = w
	for range 3 {
		if _, err := w.Emit(ctx, journal.Entry{WorkspaceID: ws, CrewID: "demo-engineers", Type: journal.EntryMissionStatus, ActorType: journal.ActorUser, ActorID: "boss", Summary: "Issue entered review"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	store := pipeline.NewStore(f.db)
	sched := pipeline.NewPipelineScheduler(pipeline.NewScheduleStore(f.db), store, pipeline.NewExecutor(store, pipeline.NewResolver(f.db), nil, w), newTestLogger())
	if _, _, err := sched.EnsureDemoSchedule(ctx, ws, "boss", "missed_schedule"); err != nil {
		t.Fatal(err)
	}
	first, created, err := f.r.demoAutomationFailure(ctx, "boss")
	if err != nil || first == "" || !created {
		t.Fatalf("create %q %v %v", first, created, err)
	}
	if id, created, err := f.r.demoAutomationFailure(ctx, "boss"); err != nil || created || id != first {
		t.Fatalf("replay %q %v %v", id, created, err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var failures, pending int
	if err := f.db.QueryRow(`SELECT (SELECT count(*) FROM journal_entries WHERE workspace_id=? AND entry_type='automation.enqueue_failed'),(SELECT count(*) FROM pending_runs WHERE workspace_id=?)`, ws, ws).Scan(&failures, &pending); err != nil || failures != 3 || pending != 0 {
		t.Fatalf("failures=%d pending=%d err=%v", failures, pending, err)
	}
}

func TestDemoProviderLogin(t *testing.T) {
	f := newInstanceFixture(t)
	seedInstanceUser(t, f.db, "demo-admin", "demo@crewship.ai", "ws-old", "OWNER")
	mustExec(t, f.db, `UPDATE users SET instance_role='ADMIN' WHERE id='demo-admin'`)
	f.r.demoWorkspace = "ws-old"
	ctx := t.Context()
	mustExec(t, f.db, `UPDATE users SET instance_role='ADMIN' WHERE id='wsadmin'`)
	first, created, err := f.r.demoExpiredLogin(ctx, "boss")
	if err != nil || !created || first == "" {
		t.Fatalf("create: %q %t %v", first, created, err)
	}
	if id, created, err := f.r.demoExpiredLogin(ctx, "boss"); err != nil || created || id != first {
		t.Fatalf("replay: %q %t %v", id, created, err)
	}
	var failures int
	if err := f.db.QueryRow(`SELECT p.failures FROM provider_login_refresh p JOIN inbox_items i ON i.id=? AND json_extract(i.payload_json,'$.credential_id')=p.credential_id WHERE p.status='needs_relogin' AND i.target_user_id='demo-admin' AND i.target_role IS NULL`, first).Scan(&failures); err != nil || failures != 1 {
		t.Fatalf("failures=%d err=%v", failures, err)
	}
	assertOnlyDemoAdminInbox(t, f)
}

func TestDemoInputRunAdmission(t *testing.T) {
	f := newInstanceFixture(t)
	ws := "ws-old"
	var err error
	f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), func(r *Router) { r.demoWorkspace = ws })
	if err != nil {
		t.Fatal(err)
	}
	seedCrewRow(t, f.db, "demo-crew", ws, "Engineering", "engineering")
	seedAgentRow(t, f.db, "demo-lead", ws, "demo-crew", "Alex", "alex", "LEAD")
	seedAgentRow(t, f.db, "demo-sam", ws, "demo-crew", "Sam", "sam", "AGENT")
	f.r.issueMutationHandler.SetMentionDispatcher(&stubMentionDispatcher{})
	ensureEncryptionKey(t)
	for _, key := range []string{"run_needs_input", "keeper_access_request"} {
		for range 2 {
			resp := f.do(f.boss, "POST", demoScenarioPath+"?workspace_id="+ws, `{"key":"`+key+`","version":1}`)
			if resp.Code != 202 {
				t.Fatalf("admission %d %s", resp.Code, resp.Body.String())
			}
		}
	}
	var slots int
	if err := f.db.QueryRow(`SELECT count(*) FROM agent_credentials ac JOIN credentials c ON c.id=ac.credential_id WHERE c.workspace_id=? AND ac.agent_id='demo-sam' AND ac.env_var_name='DEMO_DISPATCH_RECEIPT' AND c.security_level=4`, ws).Scan(&slots); err != nil || slots != 1 {
		t.Fatalf("keeper slots=%d err=%v", slots, err)
	}
	var sources int
	if err := f.db.QueryRow(`SELECT count(*) FROM mission_comments c JOIN mission_comment_mentions d ON d.comment_id=c.id JOIN missions m ON m.id=c.mission_id WHERE c.author_id='boss' AND c.chat_origin_id IS NOT NULL AND m.owner_user_id=c.author_id AND m.delegate_agent_id='demo-sam' AND d.agent_id=m.delegate_agent_id AND d.workspace_id=?`, ws).Scan(&sources); err != nil || sources != 2 {
		t.Fatalf("sources=%d err=%v", sources, err)
	}
}

func TestDemoTaskReviewRequiresOriginalHandoff(t *testing.T) {
	f := newInstanceFixture(t)
	const ws = "ws-old"
	var err error
	f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), func(r *Router) { r.demoWorkspace = ws })
	if err != nil {
		t.Fatal(err)
	}
	f.r.missionCallback = orchestrator.NewMissionEngine(f.db, nil, nil, newTestLogger())
	f.r.issueMutationHandler.SetMentionDispatcher(&stubMentionDispatcher{})
	seedCrewRow(t, f.db, "engineering", ws, "Engineering", "engineering")
	seedAgentRow(t, f.db, "lead", ws, "engineering", "Alex", "alex", "LEAD")
	seedChatRow(t, f.db, "mission", "lead", ws)
	mustExec(t, f.db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,description,status) VALUES('mission',?,'engineering','lead','trace',?,?,'PLANNING')`, ws, demoBoardMission, demoBoardMarker)
	mustExec(t, f.db, `INSERT INTO mission_tasks(id,mission_id,title,description,status,assigned_agent_id) VALUES('review','mission','Review the packing list',?,'PENDING','lead')`, demoBoardMarker)
	check := func(code int, status string) {
		t.Helper()
		resp := f.do(f.boss, "POST", demoScenarioPath+"?workspace_id="+ws, `{"key":"issue_task_review","version":1}`)
		var body struct{ Status, ID string }
		if resp.Code != code || json.Unmarshal(resp.Body.Bytes(), &body) != nil || body.Status != status || ((status == "EXISTING" || status == "CREATED") && body.ID != "review") {
			t.Fatalf("%d %s", resp.Code, resp.Body.String())
		}
	}
	check(200, "MISSING")
	mustExec(t, f.db, `INSERT INTO mission_tasks(id,mission_id,title,description,status,depends_on) VALUES('publish','mission','Hand the parcels to the courier',?,'BLOCKED','["review"]')`, demoBoardMarker)
	mustExec(t, f.db, `INSERT INTO approvals_queue(id,workspace_id,requested_by,kind,reason,payload,status) VALUES('mission-hold',?,'boss','autonomy_gate','review','{"target_id":"mission"}','denied')`, ws)
	check(200, "MISSING")
	var comments int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM mission_comments WHERE mission_id='mission'`).Scan(&comments); err != nil || comments != 0 {
		t.Fatal("held mission received work", comments, err)
	}
	mustExec(t, f.db, `DELETE FROM approvals_queue WHERE id='mission-hold'`)
	check(202, "PENDING")
	check(202, "PENDING")
	var delivery string
	if err := f.db.QueryRow(`SELECT id FROM mission_comment_mentions WHERE agent_id='lead' AND mission_id='mission'`).Scan(&delivery); err != nil {
		t.Fatal(err)
	}
	assignment := stableMentionAssignmentID(delivery)
	mustExec(t, f.db, `INSERT INTO assignments(id,workspace_id,mission_id,chat_id,assigned_by_id,assigned_to_id,created_by_user_id,task,status,outcome,result_summary) VALUES(?,?,'mission','mission','lead','lead','boss','review','COMPLETED','NEEDS_HUMAN','no structured handoff')`, assignment, ws)
	check(200, "MISSING")
	mustExec(t, f.db, `UPDATE assignments SET result_summary=? WHERE id=?`, "---HANDOFF---\nsummary: Missing signed receipt.\nconfidence: medium\nartifacts: none\noutcome: NEEDS_HUMAN\n---END HANDOFF---", assignment)
	// The finished mention already posted its result comment on the mission.
	mustExec(t, f.db, `INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at) VALUES(?,'mission','agent','lead','**Lead needs your input.**','2026-11-30T00:00:00Z','2026-11-30T00:00:00Z')`, "assignment-comment:"+assignment)
	check(200, "CREATED")
	check(200, "EXISTING")
	// A medium-confidence NEEDS_HUMAN handoff waits for the owner's approval
	// without the low-confidence review flag.
	var waiting, flagged bool
	if err := f.db.QueryRow(`SELECT status='AWAITING_APPROVAL',needs_review FROM mission_tasks WHERE completion_assignment_id=?`, assignment).Scan(&waiting, &flagged); err != nil || !waiting || flagged {
		t.Fatal("review task state", waiting, flagged, err)
	}
	var blocked bool
	if err := f.db.QueryRow(`SELECT status='BLOCKED' FROM mission_tasks WHERE id='publish'`).Scan(&blocked); err != nil || !blocked {
		t.Fatal("dependent task was released", err)
	}
}

func TestDemoBackupIncidentScopedRecovery(t *testing.T) {
	f := newInstanceFixture(t)
	const ws = "ws-old"
	f.r.demoWorkspace = ws
	ctx := t.Context()
	seedInstanceUser(t, f.db, "demo-admin", "demo@crewship.ai", ws, "OWNER")
	mustExec(t, f.db, `UPDATE users SET instance_role='ADMIN' WHERE id='demo-admin'`)
	mustExec(t, f.db, `UPDATE users SET instance_role='ADMIN' WHERE id='wsadmin'`)
	empty := func() {
		t.Helper()
		if id, _, err := f.r.demoBackupIncident(ctx, "boss"); err != nil || id != "" {
			t.Fatalf("expected absent: %q %v", id, err)
		}
	}
	empty()
	key, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	recipient := backupplan.Recipient{Name: "Demo dispatch recovery", PublicKey: key.Recipient().String()}
	if err := backupplan.InsertRecipient(ctx, f.db, &recipient, "boss", time.Now()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE backup_settings SET alert_channels='["external"]' WHERE id=1`)
	empty()
	mustExec(t, f.db, `UPDATE backup_settings SET alert_channels='[]' WHERE id=1`)
	first, created, err := f.r.demoBackupIncident(ctx, "boss")
	if err != nil || !created || first == "" {
		t.Fatalf("new %q %t %v", first, created, err)
	}
	assertOnlyDemoAdminInbox(t, f)
	check := func() {
		t.Helper()
		id, created, err := f.r.demoBackupIncident(ctx, "boss")
		if err != nil || created || id != first {
			t.Fatalf("replay %q %t %v", id, created, err)
		}
	}
	check()
	var plan, incident string
	if err := f.db.QueryRow(`SELECT json_extract(payload_json,'$.plan_id'),json_extract(payload_json,'$.incident_id') FROM inbox_items WHERE id=? AND target_user_id='demo-admin'`, first).Scan(&plan, &incident); err != nil {
		t.Fatal(err)
	}
	p, err := backupplan.GetPlan(ctx, f.db, plan)
	if err != nil || p.Enabled || len(p.WorkspaceIDs) != 1 || p.WorkspaceIDs[0] != ws || len(p.RecipientIDs) != 1 || p.RecipientIDs[0] != recipient.ID {
		t.Fatalf("plan scope %+v %v", p, err)
	}
	closed, err := backupplan.ResolveIncidents(ctx, f.db, plan, []string{backupplan.IncidentIncomplete}, time.Now())
	if err != nil || len(closed) != 1 || closed[0].ID != incident {
		t.Fatalf("close %v %v", closed, err)
	}
	(backupIncidentAlerter{db: f.db, logger: newTestLogger()}).Resolved(ctx, closed[0])
	check()
	var state string
	if err := f.db.QueryRow(`SELECT state FROM inbox_items WHERE id=?`, first).Scan(&state); err != nil || state != "resolved" {
		t.Fatalf("resolved state %s %v", state, err)
	}
}

func TestDemoApprovalHistoryHasSeparateSource(t *testing.T) {
	f := newInstanceFixture(t)
	var err error
	f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), func(r *Router) { r.demoWorkspace = "ws-old" })
	if err != nil {
		t.Fatal(err)
	}
	path := demoScenarioPath + "?workspace_id=ws-old"
	post := func(input string) string {
		t.Helper()
		rec := f.do(f.boss, "POST", path, input)
		var row struct{ ID, Status string }
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &row) != nil || row.ID == "" {
			t.Fatal(rec.Body.String())
		}
		return row.ID
	}
	active := post(`{"key":"custom","version":1}`)
	history := post(`{"key":"custom","version":2}`)
	if active == history {
		t.Fatal("live and historical decisions share a source")
	}
	wantCode(t, f.do(f.boss, "POST", "/api/v1/approvals/"+history+"/decide?workspace_id=ws-old", `{"status":"approved"}`), 200, "owner decided")
	if post(`{"key":"custom","version":2}`) != history {
		t.Fatal("lost historical decision")
	}
	var a, h string
	if err := f.db.QueryRow(`SELECT a.state,h.state FROM demo_release_samples a JOIN demo_release_samples h ON h.workspace_id=a.workspace_id WHERE a.approval_id=? AND h.approval_id=?`, active, history).Scan(&a, &h); err != nil || a != "draft" || h != "published" {
		t.Fatalf("samples %q %q %v", a, h, err)
	}
	wantCode(t, f.do(f.boss, "POST", "/api/v1/approvals/"+active+"/decide?workspace_id=ws-old", `{"status":"denied"}`), 200, "owner decided active sample")
	response := f.do(f.boss, "POST", path, `{"key":"custom","version":1}`)
	var missing struct{ Status, ID string }
	if json.Unmarshal(response.Body.Bytes(), &missing) != nil || response.Code != 200 || missing.Status != "MISSING" || missing.ID != "" {
		t.Fatal(response.Body.String())
	}
	response = f.do(f.boss, "POST", path, `{"key":"custom","version":2}`)
	var existing struct{ Status, ID string }
	if json.Unmarshal(response.Body.Bytes(), &existing) != nil || response.Code != 200 || existing.Status != "EXISTING" || existing.ID != history {
		t.Fatal(response.Body.String())
	}
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM demo_release_samples WHERE workspace_id='ws-old' AND ((approval_id=? AND state='rejected') OR (approval_id=? AND state='published'))`, active, history).Scan(&n); err != nil || n != 2 {
		t.Fatalf("historical dispositions changed: %d %v", n, err)
	}

}
