package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The error text of a run from a person's chat follows that chat on every
// route. Everybody else keeps the run and its status.
func TestRunErrorTextFollowsTheChat(t *testing.T) {
	const mark = "RUNERROR7731"
	m := newRunReaders(t)
	db := m.f.db
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	mustExec(t, db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,visibility,origin) VALUES('error-group','sweep-agent',?,'author','Group','group','UI'),('error-cron','sweep-agent',?,NULL,'Nightly','private','CRON')`, rbacWS, rbacWS)
	mustExec(t, db, `INSERT INTO chat_participants(chat_id,user_id) VALUES('error-group','member')`)
	entry := func(id, kind, run, payload, refs string) {
		mustExec(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id) VALUES(?,?,'fcrew','sweep-agent',?,?,'error','sidecar','run',?,?,NULLIF(?,''))`, id, rbacWS, now, kind, payload, refs, run)
	}
	failed := `{"exit_code":1,"error_message":"` + mark + `"}`
	all := []string{"author", "member", "viewer", "manager", "wsadmin", "wsowner"}
	runs := map[string][]string{ // run -> who reads its error text
		"private": {"author", "manager", "wsadmin", "wsowner"},
		"group":   {"author", "member", "manager", "wsadmin", "wsowner"},
		"cron":    all,
		// A run that does not say where it came from is read like a deleted one.
		"chatless": {"manager", "wsadmin", "wsowner"},
		"deleted":  {"manager", "wsadmin", "wsowner"},
	}
	for run, chat := range map[string]string{"private": "sweep-chat", "group": "error-group", "cron": "error-cron", "chatless": "", "deleted": "gone-chat"} {
		started := map[string]string{"trigger_type": "USER"}
		if chat != "" {
			started["chat_id"] = chat
		}
		raw, _ := json.Marshal(started)
		entry("start-"+run, "run.started", run, string(raw), "{}")
		entry("end-"+run, "run.failed", run, failed, "{}")
	}
	// The closing entry of the command names its chat itself, a run whose start
	// is gone has no known chat.
	entry("end-exec", "exec.command", "", failed, `{"chat_id":"sweep-chat"}`)
	entry("end-orphan", "run.failed", "orphan", failed, "{}")

	get := func(user, path string) string {
		t.Helper()
		rr := m.do(user, "GET", path, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("%s GET %s: %d %s", user, path, rr.Code, rr.Body)
		}
		return rr.Body.String()
	}
	for _, user := range all {
		reads := func(run string) bool {
			for _, reader := range runs[run] {
				if reader == user {
					return true
				}
			}
			return false
		}
		readable := 0
		for run := range runs {
			for _, path := range []string{"/api/v1/runs/" + run, "/api/v1/journal/end-" + run} {
				body := get(user, path)
				if strings.Contains(body, mark) != reads(run) {
					t.Errorf("%s GET %s: text %t, want %t", user, path, !reads(run), reads(run))
				}
				if strings.Contains(path, "/runs/") && !strings.Contains(body, `"FAILED"`) {
					t.Errorf("%s lost the status of %s: %s", user, run, body)
				}
				if strings.Contains(path, "/journal/") && !strings.Contains(body, `"exit_code":1`) {
					t.Errorf("%s lost the outcome of %s: %s", user, run, body)
				}
			}
			if reads(run) {
				readable++
			}
		}
		for _, path := range []string{"/api/v1/runs", "/api/v1/agents/sweep-agent/runs"} {
			body := get(user, path)
			if n := strings.Count(body, mark); n != readable {
				t.Errorf("%s GET %s: %d texts, want %d", user, path, n, readable)
			}
			for run := range runs {
				if !strings.Contains(body, `"`+run+`"`) {
					t.Errorf("%s GET %s misses run %s", user, path, run)
				}
			}
		}
		// The two entries of an unnamed run belong to the private chat and to an
		// unknown one.
		inJournal := readable
		if user == "manager" || user == "wsadmin" || user == "wsowner" {
			inJournal += 2
		} else if user == "author" {
			inJournal++
		}
		body := get(user, "/api/v1/journal?entry_type=run.failed,exec.command&limit=100")
		if n := strings.Count(body, mark); n != inJournal {
			t.Errorf("%s journal: %d texts, want %d", user, n, inJournal)
		}
		if n := strings.Count(body, `"id":"end-`); n != len(runs)+2 {
			t.Errorf("%s journal: %d entries, want %d", user, n, len(runs)+2)
		}
		// Searching for the text must not tell that it is there.
		var found struct{ Total int }
		if err := json.Unmarshal([]byte(get(user, "/api/v1/journal/count?q="+mark)), &found); err != nil || found.Total != inJournal {
			t.Errorf("%s finds %d entries by the text, want %d (%v)", user, found.Total, inJournal, err)
		}
		if n := strings.Count(get(user, "/api/v1/journal?q="+mark), `"id":"end-`); n != inJournal {
			t.Errorf("%s lists %d entries by the text, want %d", user, n, inJournal)
		}
	}
}
