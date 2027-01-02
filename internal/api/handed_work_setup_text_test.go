package api

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/setupfail"
)

// Work one agent handed to another and the tasks of a mission stored the same setup
// command as a run did, and repeated it in a comment, the activity and the journal.
// The person here is a plain member who may read all of it and manages no crew.
func TestOldWorkErrorsDoNotShowTheSetupOfACrew(t *testing.T) {
	const (
		mark   = "zzcommandmark"
		other  = "zzstepmark"
		reader = "member"
		issue  = "**Agent encountered an issue.** "
	)
	m := newJournalReaders(t)
	stored := map[string]string{
		"build":   "preparing the crew container failed: provisioning crew jr-crew failed: postCreateCommand \"login --credential " + mark + "\" exited with code 7: " + mark + " permission denied\nsecond line " + mark,
		"service": "container error: start crew sidecar services for crew jr-crew: postgres: PASSWORD=" + mark,
		"plain":   "exit code 2: " + other,
	}
	shown := map[string]string{
		"build":   "preparing the crew container failed: provisioning crew jr-crew failed: environment setup failed: " + setupfail.KindText(setupfail.Denied),
		"service": "container error: start crew sidecar services for crew jr-crew: " + setupfail.KindText(setupfail.Unknown),
		"plain":   stored["plain"],
	}
	quote := "I saw this: provisioning crew jr-crew failed: a person wrote zzpersonmark"
	m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,identifier,mission_type,authored_via,created_by_user_id) VALUES('work',?,'jr-crew','jr-agent','t1','Issue','PLANNING','JR-1','issue','user_api','admin')`, m.ws)
	comment := func(id, author, body, at string) {
		m.exec(`INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at) VALUES(?,'work',?,?,?,?,?)`, id, author, map[string]string{"agent": "jr-agent", "user": "admin"}[author], body, at, at)
	}
	seq := 0
	for id, text := range stored {
		seq++
		m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status,outcome,error_message,created_at) VALUES(?,?,'cron','work','jr-agent','jr-peer','Task','FAILED','FAILED',?,'2026-01-01T00:00:00Z')`, "as-"+id, m.ws, text)
		m.exec(`INSERT INTO mission_tasks(id,mission_id,title,description,status,task_order,depends_on,error_message,assignment_id,created_at,updated_at) VALUES(?,'work','Task',?,'FAILED',?,'[]',?,?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
			"mt-"+id, "The brief\n"+issue+"Error: "+text, seq, text, "as-"+id)
		comment("mc-"+id, "agent", issue+"Error: "+text, "2026-01-01T00:00:00Z")
		m.exec(`INSERT INTO mission_activity(id,mission_id,seq,actor_type,actor_id,action,details,created_at) VALUES(?,'work',?,'agent','jr-agent','task_failed',?,'2026-01-01T00:00:00Z')`, "ma-"+id, seq, issue+"Error: "+text)
		m.entry("failed-"+id, "assignment.failed", "", "assignment failed", map[string]any{"assignment_id": "as-" + id, "error": text, "error_message": text}, map[string]any{"assignment_id": "as-" + id})
		m.entry("peer-"+id, "peer.conversation", "", "jr-agent → jr-peer: FAILED ("+truncate(text, 120)+")", map[string]any{"error": text}, map[string]any{"chat_id": "cron"})
	}
	comment("mc-person", "user", quote, "2026-01-02T00:00:00Z")
	comment("mc-person-exact", "user", issue+"Error: "+quote, "2026-01-02T00:00:00Z")

	issues, missions := NewIssueHandler(m.h.db, nil, nil, newTestLogger()), &MissionHandler{db: m.h.db, logger: newTestLogger()}
	work := &AssignmentHandler{db: m.h.db, logger: newTestLogger()}
	quoted := func(text string) string { return strings.Trim(jsonText(t, text), `"`) }
	ask := func(place, path string, serve http.HandlerFunc) string {
		t.Helper()
		req := m.request(t.Context(), reader, path)
		for key, value := range map[string]string{"crewId": "jr-crew", "identifier": "JR-1", "missionId": "work", "assignmentId": "as-build"} {
			req.SetPathValue(key, value)
		}
		rr := httptest.NewRecorder()
		serve(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", place, rr.Code, rr.Body)
		}
		if strings.Contains(rr.Body.String(), mark) {
			t.Errorf("%s shows the setup of a crew: %s", place, rr.Body)
		}
		return rr.Body.String()
	}
	for place, p := range map[string]struct {
		path  string
		serve http.HandlerFunc
	}{
		"assignments": {"/?limit=100", work.List}, "issue runs": {"/?limit=100", issues.ListRuns}, "mission": {"/?include=tasks", missions.Get},
		"comments": {"/", issues.ListComments}, "activity": {"/", issues.ListActivity}, "events": {"/", issues.ListEvents}, "journal": {"/api/v1/journal?limit=500", m.h.List},
	} {
		body := ask(place, p.path, p.serve)
		for id, text := range shown {
			if place == "issue runs" { // a list cuts long errors
				text = truncateErrorForList(text)
			}
			if !strings.Contains(body, quoted(text)) {
				t.Errorf("%s does not say why %s failed: %s", place, id, body)
			}
		}
		if place == "comments" && strings.Count(body, "zzpersonmark") != 2 {
			t.Errorf("what a person wrote was changed: %s", body)
		}
	}
	// What an agent reads through the server.
	inner := "/?workspace_id=" + url.QueryEscape(m.ws)
	for place, serve := range map[string]http.HandlerFunc{
		"an agent's assignment": work.Get, "an agent's mission": (&InternalMissionHandler{db: m.h.db, logger: newTestLogger()}).Get,
		"an agent's comments": (&InternalIssueHandler{db: m.h.db, logger: newTestLogger()}).ListComments,
	} {
		if body := ask(place, inner, serve); !strings.Contains(body, quoted(shown["build"])) {
			t.Errorf("%s does not say why: %s", place, body)
		}
	}
	batch, err := missions.getBatchTasksForMissions(m.request(t.Context(), reader, "/"), []string{"work"})
	if raw := jsonText(t, batch); err != nil || len(batch["work"]) != 3 || strings.Contains(raw, mark) || !strings.Contains(raw, other) {
		t.Errorf("tasks of the mission list: %s %v", raw, err)
	}
	if text, _, _, _, _, err := renderUnreadDelta(t.Context(), m.h.db, "work", 0); err != nil || strings.Contains(text, mark) || !strings.Contains(text, other) {
		t.Errorf("the next run is told %q %v", text, err)
	}
	for word, want := range map[string]int{mark: 0, other: 2} {
		if got, _ := m.list(reader, "/api/v1/journal?q="+url.QueryEscape(word)); len(got) != want {
			t.Errorf("the journal finds %v for %q, want %d", got, word, want)
		}
	}

	// A task that corrects finished work takes over what a person asked for. An
	// agent's comment is background; the brief shows it without the setup.
	m.exec(`DELETE FROM mission_comments WHERE id<>'mc-build'`)
	m.exec(`UPDATE mission_tasks SET status='COMPLETED'`)
	m.exec(`UPDATE missions SET delegate_agent_id='jr-agent', status='TODO'`)
	req := m.request(t.Context(), "admin", "/")
	req.Method = http.MethodPost
	req.SetPathValue("crewId", "jr-crew")
	req.SetPathValue("identifier", "JR-1")
	rr := httptest.NewRecorder()
	issues.Start(rr, req)
	var task sql.NullString
	if err := m.h.db.QueryRow(`SELECT description FROM mission_tasks WHERE id NOT LIKE 'mt-%'`).Scan(&task); err != nil {
		t.Fatalf("no corrective task: %v; %d %s", err, rr.Code, rr.Body)
	}
	if strings.Contains(task.String, mark) || strings.Contains(task.String, "container error") || strings.Contains(task.String, "preparing the crew container") {
		t.Errorf("the corrective task says %q", task.String)
	}

	// What is stored did not change.
	var kept string
	if err := m.h.db.QueryRow(`SELECT json_array(a.error_message, t.error_message, c.body) FROM assignments a, mission_tasks t, mission_comments c WHERE a.id='as-build' AND t.id='mt-build' AND c.id='mc-build'`).Scan(&kept); err != nil || strings.Count(kept, mark) != 9 {
		t.Errorf("a stored error was rewritten: %s %v", kept, err)
	}
}
