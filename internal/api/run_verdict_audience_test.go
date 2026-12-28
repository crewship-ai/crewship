package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/episodic"
)

// An outcome verdict is written from the run's chat, so it is read by the same
// people. Verdicts stored without a chat find it through their run.
func TestRunVerdictFollowsChatAudience(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	for _, u := range []struct{ id, role string }{{"rv-author", "MEMBER"}, {"rv-other", "MEMBER"}, {"rv-manager", "MANAGER"}, {"rv-admin", "ADMIN"}} {
		execOrFatal(t, db, `INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, u.id, u.id+"@example.com", u.id)
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m-"+u.id, ws, u.id, u.role)
	}
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('rv-crew',?,'Crew','rv-crew')`, ws)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,status) VALUES('rv-agent',?,'rv-crew','Agent','rv-agent','IDLE')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('rv-private',?,'rv-agent','rv-author','private')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,visibility,origin) VALUES('rv-cron',?,'rv-agent','private','CRON')`, ws)

	started := func(run, chat string) {
		seedRunFixture(t, db, run, "rv-agent", ws, "", "USER", "")
		execOrFatal(t, db, `UPDATE journal_entries SET payload=json_set(payload,'$.chat_id',NULLIF(?,'')) WHERE trace_id=? AND entry_type='run.started'`, chat, run)
	}

	// The real writer, for a run from a person's chat.
	started("run-new", "rv-private")
	h := NewInternalHandler(db, "test-token", newTestLogger())
	_ = wireTestJournalForHandler(t, db, h)
	h.SetRunVerdict(staticVerdictResolver(&stubVerdictProvider{content: `{"outcome":"goal_met","verdict":"zebra new","summary":"zebra"}`}, "m"))
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/internal/runs/run-new", strings.NewReader(`{"status":"COMPLETED"}`))
	req.SetPathValue("runId", "run-new")
	rr := httptest.NewRecorder()
	h.UpdateRun(rr, req)
	h.verdictWG.Wait()
	var fresh, freshChat string
	if err := db.QueryRow(`SELECT id,COALESCE(json_extract(payload,'$.chat_id'),'') FROM journal_entries WHERE entry_type='summary.generated'`).Scan(&fresh, &freshChat); err != nil {
		t.Fatalf("update run = %d %s: %v", rr.Code, rr.Body, err)
	}
	if freshChat != "rv-private" {
		t.Errorf("new verdict records chat %q", freshChat)
	}

	stored := func(id, run, payload string) {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,refs,trace_id) VALUES(?,?,'rv-crew','rv-agent',?,'summary.generated','system',?,?,'{}',NULLIF(?,''))`,
			id, ws, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "zebra "+id, payload, run)
	}
	started("run-old", "rv-private")
	started("run-gone", "rv-deleted")
	started("run-cron", "rv-cron")
	started("run-nochat", "")
	stored("old", "run-old", `{"verdict":"zebra"}`)
	stored("gone", "run-gone", `{}`)
	stored("unknown", "run-missing", `{}`)
	stored("cron", "run-cron", `{}`)
	stored("nochat", "run-nochat", `{}`)
	stored("routine", "", `{"pipeline_id":"p","run_id":"r"}`)

	open := []string{"cron"}
	personal := []string{fresh, "old"}
	operators := []string{"gone", "unknown", "nochat", "routine"}
	all := append(append(append([]string{}, open...), personal...), operators...)
	read := auditedReaderDB(t, db)
	jh := NewJournalHandler(read, newTestLogger(), noopEmitter{})
	ah := NewAutomationHandler(read, newTestLogger())
	for _, tc := range []struct {
		user, role string
		want       [][]string
	}{
		{owner, "OWNER", [][]string{open, personal, operators}},
		{"rv-admin", "ADMIN", [][]string{open, personal, operators}},
		{"rv-author", "MEMBER", [][]string{open, personal}},
		{"rv-other", "MEMBER", [][]string{open}},
		{"rv-manager", "MANAGER", [][]string{open, personal, operators}},
	} {
		t.Run(tc.user, func(t *testing.T) {
			want := map[string]bool{}
			for _, ids := range tc.want {
				for _, id := range ids {
					want[id] = true
				}
			}
			check := func(where, body string) {
				t.Helper()
				for _, id := range all {
					if strings.Contains(body, `"id":"`+id+`"`) != want[id] {
						t.Errorf("%s: verdict %q visible=%v, want %v", where, id, !want[id], want[id])
					}
				}
			}
			call := func(serve http.HandlerFunc, method, path, body string) string {
				rr := httptest.NewRecorder()
				serve(rr, withWorkspaceUser(httptest.NewRequest(method, path, strings.NewReader(body)), tc.user, ws, tc.role))
				if rr.Code != http.StatusOK {
					t.Fatalf("%s = %d %s", path, rr.Code, rr.Body)
				}
				return rr.Body.String()
			}
			check("list", call(jh.List, http.MethodGet, "/api/v1/journal?entry_type=summary.generated", ""))
			check("search", call(jh.List, http.MethodGet, "/api/v1/journal?q=zebra", ""))
			var count struct{ Total int }
			_ = json.Unmarshal([]byte(call(jh.Count, http.MethodGet, "/api/v1/journal/count?entry_type=summary.generated", "")), &count)
			if count.Total != len(want) {
				t.Errorf("count = %d, want %d", count.Total, len(want))
			}
			for _, id := range all {
				req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/journal/"+id, nil), tc.user, ws, tc.role)
				req.SetPathValue("id", id)
				rr := httptest.NewRecorder()
				jh.Get(rr, req)
				if (rr.Code == http.StatusOK) != want[id] {
					t.Errorf("get %q = %d, want visible=%v", id, rr.Code, want[id])
				}
			}
			// The rule preview returns whole entries as samples (at most five).
			preview := call(ah.PreviewMatch, http.MethodPost, "/api/v1/automations/preview", `{"event_type":"summary.generated"}`)
			for _, id := range all {
				if !want[id] && strings.Contains(preview, `"id":"`+id+`"`) {
					t.Errorf("automation preview shows verdict %q", id)
				}
			}
		})
	}

	for _, emb := range []episodic.Embedder{nil, stubHybridEmbedder{}} {
		if emb != nil {
			// Vectors made before the rule existed.
			for _, id := range all {
				execOrFatal(t, db, `INSERT INTO journal_embeddings(entry_id,workspace_id,crew_id,agent_id,model,dim,vector,indexed_at) VALUES(?,?,'rv-crew','rv-agent','stub',?,?,datetime('now'))`,
					id, ws, emb.Dim(), episodic.EncodeVector(make([]float32, emb.Dim())))
			}
		}
		hits, err := episodic.HybridRecall(context.Background(), db, emb, episodic.Query{WorkspaceID: ws, AgentID: "rv-agent", Scope: episodic.ScopeOwn, QueryText: "zebra", K: 20})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, hit := range hits {
			got[hit.EntryID] = true
		}
		for _, id := range all {
			// A verdict that does not say where it came from is not recalled.
			if got[id] != (id == "cron") {
				t.Errorf("recall (embedder %v): verdict %q recalled=%v", emb != nil, id, got[id])
			}
		}
	}
}
