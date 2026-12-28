package database

import (
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// Work that had finished before origins were kept got none from the upgrade. Its
// text stays with owners, admins and managers, also after somebody starts the
// old issue again. New work on it is open.
func TestUpgradeKeepsFinishedWorkFromMembers(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := applyMigrationsUpTo(t.Context(), db, 20261013174958-1, logger); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`)
	exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','w','Crew','crew')`)
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a','w','crew','A','a')`)
	work := func(id, mission, at string) {
		exec(`INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES(?,'w',?,'a','a','text','COMPLETED',?)`, id, mission, at)
		exec(`INSERT INTO peer_conversations(id,workspace_id,crew_id,chat_id,from_agent_id,to_agent_id,question,status,created_at) VALUES(?,'w','crew',?,'a','a','text','COMPLETED',?)`, id, mission, at)
		exec(`INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,status,created_at) VALUES(?,'w','crew',?,'a','text','RESOLVED',?)`, id, mission, at)
		exec(`INSERT INTO mission_tasks(id,mission_id,title,status,result_summary,created_at) VALUES(?,?,'Task','COMPLETED','text',?)`, id, mission, at)
		exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES(?,'w',?,'assignment.completed','agent','text','{}',json_object('chat_id',?,'assignment_id',?))`, id, at, mission, id)
	}
	issue := func(id, kind, status, via, at string) {
		exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,mission_type,authored_via,created_by_user_id,created_at) VALUES(?,'w','crew','a',?,'Issue',?,?,NULLIF(?,''),NULLIF(?,''),?)`, id, id, status, kind, via, via, at)
		exec(`INSERT INTO chats(id,workspace_id,agent_id,mode) VALUES(?,'w','a','MISSION')`, id)
		work("work-"+id, id, at)
	}
	const before, after = "2026-05-19T00:00:00Z", "2099-01-01T00:00:00Z"
	old := []string{}
	for _, status := range []string{"COMPLETED", "FAILED", "CANCELLED"} {
		for _, kind := range []string{"orchestration", "issue"} {
			issue("old-"+kind+"-"+status, kind, status, "", before)
			old = append(old, "old-"+kind+"-"+status)
		}
	}
	issue("old-app", "issue", "COMPLETED", "user_api", before)
	issue("old-watch", "issue", "COMPLETED", "recurring", before)
	exec(`INSERT INTO page_panel_alerts(panel_id,gate_key,issue_id,opened_at) VALUES('panel','sla','old-watch',?)`, before)
	old = append(old, "old-app", "old-watch")
	if err := Migrate(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	for _, id := range old {
		var origin sql.NullString
		if err := db.QueryRowContext(t.Context(), `SELECT chat_origin_id FROM missions WHERE id=?`, id).Scan(&origin); err != nil || origin.Valid {
			t.Fatalf("%s got the origin %v %v", id, origin, err)
		}
	}
	for user, role := range map[string]string{"owner": "OWNER", "manager": "MANAGER", "member": "MEMBER", "viewer": "VIEWER"} {
		exec(`INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@example.test")
		exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,'w',?,?)`, user, user, role)
	}
	reads := func(user, id string) map[string]bool {
		t.Helper()
		out := map[string]bool{}
		for place, q := range map[string]struct {
			sql  string
			args []any
		}{
			"assignment": {`SELECT ` + chataudience.AssignmentReadSQL("a") + ` FROM assignments a WHERE a.id=?`, chataudience.HandedWorkReadArgs(user)},
			"talk":       {`SELECT ` + chataudience.PeerConversationReadSQL("pc") + ` FROM peer_conversations pc WHERE pc.id=?`, chataudience.HandedWorkReadArgs(user)},
			"question":   {`SELECT ` + chataudience.EscalationReadSQL + ` FROM escalations e WHERE e.id=?`, chataudience.EscalationReadArgs(user)},
			"task":       {`SELECT ` + chataudience.MissionTaskReadSQL + ` FROM mission_tasks mt JOIN missions m ON m.id=mt.mission_id WHERE mt.id=?`, chataudience.MissionTaskReadArgs(user)},
			"journal":    {`SELECT ` + chataudience.JournalTextReadSQL + ` FROM journal_entries WHERE id=?`, chataudience.JournalTextReadArgs(user)},
		} {
			var readable bool
			if err := db.QueryRowContext(t.Context(), q.sql, append(q.args, id)...).Scan(&readable); err != nil {
				t.Fatalf("%s %s: %v", place, id, err)
			}
			out[place] = readable
		}
		return out
	}
	check := func(when, id string, everybody bool) {
		t.Helper()
		for _, user := range []string{"owner", "manager", "member", "viewer"} {
			for place, readable := range reads(user, "work-"+id) {
				if want := everybody || user == "owner" || user == "manager"; readable != want {
					t.Errorf("%s: %s reads the %s of %s %v, want %v", when, user, place, id, readable, want)
				}
			}
		}
	}
	for _, id := range old {
		check("after the upgrade", id, false)
	}
	exec(`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('app','w','web-admission:x','','','{"kind":"web_issue"}',?)`, after)
	exec(`UPDATE missions SET chat_origin_id='app',status='IN_PROGRESS'`)
	for _, id := range old {
		check("started again", id, false)
	}
	exec(`INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,created_at,chat_origin_id) VALUES('again','w','old-app','a','a','text','COMPLETED',?,'app')`, after)
	var open bool
	if err := db.QueryRowContext(t.Context(), `SELECT `+chataudience.AssignmentReadSQL("a")+` FROM assignments a WHERE a.id='again'`, chataudience.HandedWorkReadArgs("member")...).Scan(&open); err != nil || !open {
		t.Errorf("new work on an old issue is open to a member: %v %v", open, err)
	}
	issue("new-app", "issue", "COMPLETED", "user_api", after)
	issue("new-watch", "issue", "COMPLETED", "recurring", after)
	exec(`INSERT INTO page_panel_alerts(panel_id,gate_key,issue_id,opened_at) VALUES('panel','wake:1','new-watch',?)`, after)
	issue("new-unknown", "orchestration", "COMPLETED", "", after)
	check("new work", "new-app", true)
	check("new work", "new-watch", true)
	check("new work", "new-unknown", false)
}
