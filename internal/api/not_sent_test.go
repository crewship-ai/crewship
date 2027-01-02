package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

const heldCreate = `{"id":"create","type":"crewship","action":"issue.create","args":{"title":"About {{ inputs.note }}"}}`

type notSentRig struct {
	*syncWaitRig
	*testing.T
	exec *pipeline.Executor
}

func newNotSentRig(t *testing.T) *notSentRig {
	r := &notSentRig{syncWaitRig: newSyncWaitRig(t), T: t}
	r.do(`UPDATE workspace_members SET access_mode='trusted'`)
	for person, role := range map[string]string{"admin": "ADMIN", "manager": "MANAGER", "member": "MEMBER"} {
		r.do(`INSERT INTO users(id,email) VALUES(?,?)`, person, person+"@example.com")
		r.do(`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES(?,?,?,?,'trusted')`, "m-"+person, r.ws, person, role)
	}
	r.exec = r.h.newExecutor()
	return r
}

func (r *notSentRig) do(query string, args ...any) {
	r.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.Fatalf("%s: %v", query, err)
	}
}

// waiting runs the routine up to its approval and makes the start one that an
// earlier version stored for an automation, without the event.
func (r *notSentRig) waiting(slug, steps string) (run, token string) {
	r.Helper()
	r.seedPipeline(r.T, "p-"+slug, slug, `{"dsl_version":"1.0","name":"`+slug+`","inputs":[{"name":"note","type":"string"}],"steps":[`+steps+`]}`)
	approveStoredRoutines(r.T, r.db)
	res, err := r.exec.Run(r.Context(), pipeline.RunInput{PipelineID: "p-" + slug, WorkspaceID: r.ws, Mode: pipeline.ModeRun, TriggeredVia: pipeline.TriggeredViaManual, InvokingUserID: r.user, Inputs: map[string]any{"note": "secret-note"}})
	if err != nil {
		r.Fatal(err)
	}
	r.do(`UPDATE pipeline_runs SET triggered_via='automation',triggered_by_id='rule',invoking_user_id=NULL WHERE id=?`, res.RunID)
	r.do(`INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,metadata_json,fire_at,status,fired_run_id,triggered_via,triggered_by_id) VALUES(?,?,?,?,'{"automation_id":"rule"}','2026-12-20T10:00:00Z','fired',?,'automation','rule')`, "q-"+slug, r.ws, "p-"+slug, slug, res.RunID)
	if err := r.db.QueryRow(`SELECT token FROM pipeline_waitpoints WHERE pipeline_run_id=? AND status='pending'`, res.RunID).Scan(&token); err != nil {
		r.Fatalf("%s: %+v %v", slug, res, err)
	}
	return res.RunID, token
}

func (r *notSentRig) approve(run, token, person string) (status, reason string) {
	r.Helper()
	if err := r.wp.CompleteApproval(r.Context(), r.ws, token, true, person, ""); err != nil {
		r.Fatal(err)
	}
	r.exec.ResumeAfterApproval(run, newTestLogger())
	return r.ended(run)
}

func (r *notSentRig) ended(run string) (status, reason string) {
	r.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if err := r.db.QueryRow(`SELECT status,COALESCE(error_message,'') FROM pipeline_runs WHERE id=?`, run).Scan(&status, &reason); err != nil {
			r.Fatal(err)
		}
		if status == "failed" || status == "completed" {
			return
		}
	}
	r.Fatalf("%s did not end: %s", run, status)
	return
}

// told is who has a message, with its title.
func (r *notSentRig) told() map[string]string {
	r.Helper()
	rows, err := r.db.Query(`SELECT target_user_id,title,COALESCE(body_md,''),payload_json,source_id,blocking,actions_json,COALESCE(target_role,'') FROM inbox_items WHERE kind='message' AND json_extract(payload_json,'$.subkind')=?`, pipeline.NotSentSubkind)
	if err != nil {
		r.Fatal(err)
	}
	defer rows.Close()
	found := map[string]string{}
	for rows.Next() {
		var person, title, body, payload, source, actions, role string
		var blocking int
		if err := rows.Scan(&person, &title, &body, &payload, &source, &blocking, &actions, &role); err != nil {
			r.Fatal(err)
		}
		if found[person] != "" || blocking != 0 || actions != "[]" || role != "" || !strings.HasPrefix(payload, `{"routine_id":"p-`) || strings.Count(payload, ":") != 2 {
			r.Errorf("message of %s: blocking %d, actions %s, role %q, payload %s", person, blocking, actions, role, payload)
		}
		var known int
		if err := r.db.QueryRow(`SELECT COUNT(*) FROM pipeline_waitpoints WHERE instr(?,token)>0 OR instr(?,pipeline_run_id)>0`, title+body+source, title+body+source).Scan(&known); err != nil || known != 0 || strings.Contains(title+body, "secret") {
			r.Errorf("the message says too much: %q %q %q %v", title, body, source, err)
		}
		found[person] = title
	}
	return found
}

// Whoever may decide about an action, and the one who did, learns that nothing
// came of the approval. The card of the decision stays decided.
func TestApprovedActionThatWasStoppedIsReported(t *testing.T) {
	r := newNotSentRig(t)
	run, token := r.waiting("held", heldCreate)
	var card inboxItemResponse
	read := func() {
		req := withWorkspaceUser(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x?kind=waitpoint", nil), "admin", r.ws, "ADMIN")
		rr := httptest.NewRecorder()
		NewInboxHandler(r.db, newTestLogger(), nil).List(rr, req)
		var list struct{ Rows []inboxItemResponse }
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Rows) != 1 {
			t.Fatal(rr.Code, rr.Body.String(), err)
		}
		card = list.Rows[0]
	}
	read()
	if !strings.HasPrefix(card.Warning, "If you approve this, this step will not be carried out: it is not known what started") {
		t.Errorf("the card warns %q", card.Warning)
	}
	status, reason := r.approve(run, token, "admin")
	if status != "failed" || r.actions.executed() != 0 || !strings.Contains(reason, "it is not known what started this run") || strings.Contains(reason, "event") || strings.Contains(reason, "chat") {
		t.Errorf("%s %q, %d actions", status, reason, r.actions.executed())
	}
	const title = "This action was approved but was not carried out."
	if got := r.told(); len(got) != 2 || got[r.user] != title || got["admin"] != title {
		t.Errorf("told %v", got)
	}
	if read(); card.State != "resolved" || card.ResolvedAction != "approved" || card.Warning != "" {
		t.Errorf("the decided card: %+v", card)
	}

	// Stopping at the step once more brings no message back.
	r.do(`UPDATE inbox_items SET state='resolved',resolved_action='archived' WHERE kind='message' AND target_user_id='admin'`)
	r.do(`UPDATE pipeline_runs SET status='waiting',ended_at=NULL,error_message=NULL WHERE id=?`, run)
	r.exec.ResumeAfterApproval(run, newTestLogger())
	r.ended(run)
	var state string
	if err := r.db.QueryRow(`SELECT state FROM inbox_items WHERE kind='message' AND target_user_id='admin'`).Scan(&state); err != nil || state != "resolved" || len(r.told()) != 2 {
		t.Errorf("after a repeat: %q %v %v", state, r.told(), err)
	}
}

// A stopped step without an approval of its own is reported to everybody who
// looks after routines. An approval it did not wait for changes nothing.
func TestStoppedStepReportsOnlyItsOwnGate(t *testing.T) {
	gate := func(id, needs string) string {
		return `{"id":"` + id + `","type":"wait"` + needs + `,"wait":{"kind":"approval","approval_prompt":"Go on?"}}`
	}
	send := func(needs string) string {
		return `{"id":"send","type":"http"` + needs + `,"http":{"method":"POST","url":"https://example.com","body":"{{ inputs.note }}"}}`
	}
	for name, c := range map[string]struct {
		steps string
		told  int
	}{
		"before":  {gate("ok", "") + `,` + send(""), 3},
		"needed":  {gate("ok", "") + `,` + send(`,"needs":["ok"]`), 3},
		"another": {gate("ok", "") + `,{"id":"other","type":"transform","transform":{"input":"1","expression":"."}},` + send(`,"needs":["other"]`), 3},
	} {
		t.Run(name, func(t *testing.T) {
			r := newNotSentRig(t)
			run, token := r.waiting("gated", c.steps)
			warning, err := pipeline.ApprovalWarning(t.Context(), r.db, r.ws, token)
			if err != nil || !strings.Contains(warning, "may have no effect") {
				t.Errorf("warning %q %v", warning, err)
			}
			if status, reason := r.approve(run, token, "manager"); status != "failed" || !strings.Contains(reason, "not sent") {
				t.Errorf("%s %q", status, reason)
			}
			got := r.told()
			if len(got) != c.told || c.told > 0 && (got["manager"] != "This step was not carried out." || got["member"] != "") {
				t.Errorf("told %v", got)
			}
		})
	}
}

// A run does not end while nobody could be told. The next start of the server
// takes it up, stops at the same step and tells them.
func TestStoppedStepIsReportedAfterAFailedWrite(t *testing.T) {
	r := newNotSentRig(t)
	run, token := r.waiting("held", heldCreate)
	r.do(`CREATE TRIGGER no_messages BEFORE INSERT ON inbox_items WHEN NEW.kind='message' BEGIN SELECT RAISE(ABORT,'no room'); END`)
	if err := r.wp.CompleteApproval(t.Context(), r.ws, token, true, "admin", ""); err != nil {
		t.Fatal(err)
	}
	r.exec.ResumeAfterApproval(run, newTestLogger())
	time.Sleep(2 * time.Second)
	var status string
	if err := r.db.QueryRow(`SELECT status FROM pipeline_runs WHERE id=?`, run).Scan(&status); err != nil || status == "failed" || status == "completed" || len(r.told()) != 0 {
		t.Fatalf("the run ended untold: %q %v", status, err)
	}
	r.do(`DROP TRIGGER no_messages`)
	next := NewPipelineHandler(r.db, newTestLogger(), &stubRunner{output: "ok"}, nil)
	next.SetRunStore(pipeline.NewRunStore(r.db))
	next.SetRunRegistry(pipeline.NewRunRegistry())
	next.SetWaitpointStore(r.wp)
	next.SetCrewshipActions(r.actions)
	next.SetLifecycleContext(t.Context())
	if _, _, err := next.newExecutor().ResumeInterruptedRuns(t.Context(), newTestLogger()); err != nil {
		t.Fatal(err)
	}
	if status, _ := r.ended(run); status != "failed" || len(r.told()) != 2 || r.actions.executed() != 0 {
		t.Errorf("after the restart: %s, told %v", status, r.told())
	}
}

// Fixed text goes out, so its card does not warn.
func TestApprovalOfFixedTextDoesNotWarn(t *testing.T) {
	r := newNotSentRig(t)
	run, token := r.waiting("fixed", `{"id":"create","type":"crewship","action":"issue.create","args":{"title":"Weekly check"}}`)
	if warning, err := pipeline.ApprovalWarning(t.Context(), r.db, r.ws, token); err != nil || warning != "" {
		t.Errorf("warning %q %v", warning, err)
	}
	if status, reason := r.approve(run, token, "admin"); status != "completed" || r.actions.executed() != 1 || len(r.told()) != 0 {
		t.Errorf("%s %q, told %v", status, reason, r.told())
	}
}

// The routine is named while the message is read, to a member who may see
// routines, and never by its id.
func TestStoppedStepNamesTheRoutineToItsReaders(t *testing.T) {
	r := newNotSentRig(t)
	run, token := r.waiting("named", heldCreate)
	r.do(`UPDATE pipelines SET name='Weekly *report*' WHERE id='p-named'`)
	r.approve(run, token, "admin")
	h := NewInboxHandler(r.db, newTestLogger(), nil)
	// Put a newer, unrelated message before the match.
	r.do(`INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,state,created_at)
 VALUES('later',?,'message','other','admin','Another message','unread','2099-01-01T00:00:00Z')`, r.ws)
	check := func(when string, named bool) {
		t.Helper()
		const query = "kind=message&limit=1&q=wEeKlY"
		var page inboxListResponse
		var counts inboxCountsResponse
		readInboxAs(t, h.List, "admin", r.ws, "ADMIN", query, &page)
		readInboxAs(t, h.Counts, "admin", r.ws, "ADMIN", query, &counts)
		if (len(page.Rows) == 1) != named || counts.Total != len(page.Rows) {
			t.Errorf("%s: searched page=%d count=%d want match=%v", when, len(page.Rows), counts.Total, named)
		}

		t.Helper()
		list := httptest.NewRecorder()
		h.List(list, withWorkspaceUser(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x?kind=message&offset=1", nil), "admin", r.ws, "ADMIN"))
		var got struct{ Rows []inboxItemResponse }
		if err := json.Unmarshal(list.Body.Bytes(), &got); err != nil || len(got.Rows) != 1 {
			t.Fatal(when, list.Code, list.Body.String(), err)
		}
		req := withWorkspaceUser(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", nil), "admin", r.ws, "ADMIN")
		req.SetPathValue("itemId", got.Rows[0].ID)
		req.SetPathValue("id", got.Rows[0].ID)
		one := httptest.NewRecorder()
		h.Get(one, req)
		for _, body := range []string{list.Body.String(), one.Body.String()} {
			if !strings.Contains(body, "was not carried out") || strings.Contains(body, "Weekly") != named || strings.Contains(body, "p-named") {
				t.Errorf("%s: %s", when, body)
			}
		}
		if named && (got.Rows[0].RoutineName != "Weekly *report*" || !strings.HasPrefix(got.Rows[0].BodyMD, `Routine: Weekly \*report\*`)) {
			t.Errorf("%s: %q %q", when, got.Rows[0].RoutineName, got.Rows[0].BodyMD)
		}
	}
	check("member", true)
	r.do(`UPDATE workspace_members SET role='VIEWER',access_mode='restricted' WHERE user_id='admin'`)
	check("guest", false)
	r.do(`UPDATE workspace_members SET role='ADMIN',access_mode='trusted' WHERE user_id='admin'`)
	r.do(`UPDATE pipelines SET deleted_at='2026-12-26T10:00:00Z' WHERE id='p-named'`)
	check("deleted routine", false)
}

// Without any approval the people who look after routines are told once a day.
func TestStoppedStepWithoutApprovalIsReportedOnce(t *testing.T) {
	r := newNotSentRig(t)
	for _, def := range []string{
		`{"id":"send","type":"http","http":{"method":"POST","url":"https://example.com","body":"{{ inputs.note }}"}}`,
		`{"id":"each","type":"foreach","foreach":{"items":"[\"a\",\"b\"]","as":"one","steps":[{"id":"send","type":"http","http":{"method":"POST","url":"https://example.com","body":"{{ inputs.one }}"}}]}}`,
	} {
		r.do(`DELETE FROM inbox_items`)
		r.do(`DELETE FROM pending_runs`)
		r.do(`DELETE FROM pipelines WHERE id='p-plain'`)
		r.seedPipeline(t, "p-plain", "plain", `{"dsl_version":"1.0","name":"plain","inputs":[{"name":"note","type":"string"}],"steps":[`+def+`]}`)
		approveStoredRoutines(t, r.db)
		for range 2 {
			res, err := r.exec.Run(t.Context(), pipeline.RunInput{PipelineID: "p-plain", WorkspaceID: r.ws, Mode: pipeline.ModeRun, TriggeredVia: "automation", TriggeredByID: "rule", Inputs: map[string]any{"note": "secret-note"}})
			if err != nil || res.Status != "FAILED" {
				t.Fatalf("%+v %v", res, err)
			}
			if status, _ := r.ended(res.RunID); status != "failed" {
				t.Error(status)
			}
		}
		const title = "This step was not carried out."
		if got := r.told(); len(got) != 3 || got[r.user] != title || got["admin"] != title || got["manager"] != title {
			t.Errorf("told %v", got)
		}
	}
}

func TestInboxRoutinePageQueryCount(t *testing.T) {
	r := newNotSentRig(t)
	_, token := r.waiting("bulk", heldCreate)
	var seq int
	var name, file string
	if err := r.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &file); err != nil || file == "" {
		t.Fatalf("no database file: %v", err)
	}
	db, counter := newCountingSQLDB(t, file)
	h := NewInboxHandler(db, newTestLogger(), nil)
	// Give every card a distinct source so caching repeated tokens cannot pass.
	r.do(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<249)
 INSERT INTO pipeline_waitpoints(token,workspace_id,pipeline_run_id,step_id,kind,status,timeout_at)
 SELECT 'bulk-'||i,workspace_id,pipeline_run_id,step_id,kind,status,timeout_at FROM n,pipeline_waitpoints WHERE token=?`, token)
	r.do(`INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,state,created_at)
 SELECT CASE WHEN token='bulk-1' THEN 'top' ELSE token END,workspace_id,'waitpoint',token,'admin','Approve','unread','2099-01-01' FROM pipeline_waitpoints WHERE token LIKE 'bulk-%'`)
	r.do(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<250)
 INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,state,payload_json,created_at)
 SELECT 'note-'||i,?,'message','note-'||i,'admin','Update','unread','{"subkind":"approved_not_sent","routine_id":"p-bulk"}','2099-01-01' FROM n`, r.ws)
	count := func(limit string, want int) int {
		counter.reset()
		var page inboxListResponse
		readInboxAs(t, h.List, "admin", r.ws, "ADMIN", "limit="+limit, &page)
		if len(page.Rows) != want {
			t.Fatalf("got %d rows, want %d", len(page.Rows), want)
		}
		for _, row := range page.Rows {
			if row.Kind == "waitpoint" && row.Warning == "" || row.Kind == "message" && row.RoutineName == "" {
				t.Fatalf("missing routine information on %s", row.ID)
			}
		}
		return counter.count()
	}
	small, full := count("2", 2), count("500", 500)
	t.Logf("SQL statements for 2/500 rows: %d/%d", small, full)
	if full != small {
		t.Errorf("statement count grew with page size: %d to %d", small, full)
	}
}
