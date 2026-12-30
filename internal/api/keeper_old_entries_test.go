package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Version 0.1.0-rc.5 wrote the words of an agent, the judge and the operator into
// the journal. Owners and admins read those entries as facts too: in the list, one
// by one, by search and in the log of a run.
func TestOldKeeperEntriesAreReadAsFacts(t *testing.T) {
	h, db, user, ws := runsHandlerRig(t)
	seedRunsPipeline(t, db, ws, "pl-old", "old-pipe")
	seedRunRow(t, db, ws, "pl-old", "old-pipe", "prn_old", "completed")
	for _, row := range [][4]string{
		{"ko-1", "keeper.request", "Riley requested credential prod-ssh", `{"request_id":"kr1","credential_id":"c1","credential_name":"prod-ssh","security_level":2,"task_id":"","intent":"zebra-intent"}`},
		{"ko-2", "keeper.decision", "keeper DENY command with credential prod-ssh for Riley (risk 7)", `{"request_id":"kr1","request_type":"execute","credential_id":"c1","credential_name":"prod-ssh","decision":"DENY","risk_score":7,"security_level":2,"intent":"zebra-intent","command":"zebra-command","reason":"zebra-reason"}`},
		{"ko-3", "keeper.decision", "credential escalation resolved as ALLOW for agent a1: zebra-note", `{"decision":"ALLOW","request_type":"access"}`},
	} {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,entry_type,severity,actor_type,actor_id,summary,payload,refs,trace_id,agent_id,ts)
			VALUES(?,?,?,'warn','keeper','keeper',?,?,'{}','prn_old',NULL,'2026-12-01T00:00:0'||substr(?,4)||'Z')`, row[0], ws, row[1], row[2], row[3], row[0])
	}
	jh := NewJournalHandler(db, newTestLogger(), nil)
	get := func(serve http.HandlerFunc, target string, path ...string) string {
		r := withWorkspaceUser(httptest.NewRequest(http.MethodGet, target, nil), user, ws, "OWNER")
		for i := 0; i+1 < len(path); i += 2 {
			r.SetPathValue(path[i], path[i+1])
		}
		w := httptest.NewRecorder()
		serve(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", target, w.Code, w.Body)
		}
		return w.Body.String()
	}
	for where, got := range map[string]string{
		"list":       get(jh.List, "/api/v1/journal?limit=20"),
		"entry":      get(jh.Get, "/api/v1/journal/ko-2", "id", "ko-2"),
		"run log":    get(h.RunLogs, "/api/v1/workspaces/"+ws+"/pipeline-runs/prn_old/logs", "runId", "prn_old"),
		"search":     get(jh.List, "/api/v1/journal?q=Riley"),
		"noted note": get(jh.Get, "/api/v1/journal/ko-3", "id", "ko-3"),
	} {
		if strings.Contains(got, "zebra") || !strings.Contains(got, "ko-") && where != "run log" || where != "noted note" && !strings.Contains(got, "keeper DENY command with credential prod-ssh for Riley (risk 7)") {
			t.Errorf("%s: %s", where, got)
		}
	}
	for _, word := range []string{"zebra-intent", "zebra-command", "zebra-reason", "zebra-note"} {
		if got := get(jh.List, "/api/v1/journal?q="+word); strings.Contains(got, "ko-") {
			t.Errorf("%q is found: %s", word, got)
		}
	}
	var stored int
	if err := db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE summary||payload LIKE '%zebra%'`).Scan(&stored); err != nil || stored != 3 {
		t.Errorf("stored entries with words=%d %v", stored, err)
	}
}
