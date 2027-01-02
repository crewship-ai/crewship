package sidecar

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// An agent of crew-1 calls its own sidecar with the ids of crew-2, through the
// real API router. Nothing that belongs to crew-2 may come back.
func TestCrewBoundary_AgentCannotReachSiblingCrewThroughSidecar(t *testing.T) {
	const marker = "CREW-B-ONLY-7731"
	db := testutil.MigratedSQLDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('owner','owner@example.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('ws-1','W','w')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m','ws-1','owner','OWNER')`,
		`INSERT INTO crews(id,workspace_id,name,slug,issue_prefix) VALUES('crew-1','ws-1','One','one','ONE'),('crew-2','ws-1','Two','two','TWO')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug,agent_role,status) VALUES('agent-boot','ws-1','crew-1','Boot','boot','LEAD','IDLE'),('agent-two','ws-1','crew-2','Two','two','LEAD','IDLE')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,title) VALUES('chat-1','ws-1','agent-boot','owner','one'),('chat-2','ws-1','agent-two','owner','` + marker + `')`,
		`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,description,status,mission_type,identifier,number,created_at,updated_at) VALUES
			('own-issue','ws-1','crew-1','agent-boot','t1','OWN-ISSUE','','TODO','issue','ONE-1',1,datetime('now'),datetime('now')),
			('issue-2','ws-1','crew-2','agent-two','t2','` + marker + `','` + marker + `','TODO','issue','TWO-1',1,datetime('now'),datetime('now')),
			('mission-2','ws-1','crew-2','agent-two','t3','` + marker + `','','PLANNING','orchestration',NULL,NULL,datetime('now'),datetime('now'))`,
		`INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at) VALUES('comment-2','issue-2','agent','agent-two','` + marker + `',datetime('now'),datetime('now'))`,
		`INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,result_summary,created_at) VALUES('assignment-2','ws-1','chat-2','agent-two','agent-two','` + marker + `','COMPLETED','` + marker + `',datetime('now'))`,
		`INSERT INTO credentials(id,workspace_id,name,type,provider,encrypted_value,status,scope,created_by,created_at) VALUES('credential-2','ws-1','` + marker + `','API_KEY','ANTHROPIC','enc','ACTIVE','CREW','owner',datetime('now'))`,
		`INSERT INTO credential_crews(credential_id,crew_id) VALUES('credential-2','crew-2')`,
		`INSERT INTO keeper_requests(id,requesting_agent_id,requesting_crew_id,credential_id,intent,created_at) VALUES('keeper-2','agent-two','crew-2','credential-2','` + marker + `',datetime('now'))`,
		`INSERT INTO crew_messages(id,workspace_id,from_crew_id,to_crew_id,from_agent_id,content,created_at) VALUES('message-2','ws-1','crew-2','crew-2','agent-two','` + marker + `',datetime('now'))`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	router, err := api.NewRouter(db, hostAuthorityJWTSecret, runTestLogger(), api.WithInternalToken(runTestMaster))
	if err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(router)
	defer host.Close()
	side, key := newRunIdentityServer(t)
	side.ipc.BaseURL = host.URL
	side.ipc.Token = internaltoken.DeriveCrewToken(runTestMaster, "ws-1", "crew-1")
	token := internaltoken.DeriveAgentRunToken(key, "ws-1", "agent-boot", "run-boot")
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:9119"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		side.buildHandler(side.proxy).ServeHTTP(rr, req)
		return rr
	}
	if rr := call("GET", "/issue/ONE-1", ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "OWN-ISSUE") {
		t.Fatalf("own issue is not readable: %d %s", rr.Code, rr.Body)
	}
	for _, p := range []struct{ method, path, body string }{
		{"GET", "/issues", ""},
		{"GET", "/issues?crew_id=crew-2", ""},
		{"GET", "/issue/TWO-1", ""},
		{"GET", "/issue/TWO-1?crew_id=crew-2", ""},
		{"GET", "/issue/TWO-1/comments", ""},
		{"GET", "/issue/TWO-1/attachments", ""},
		{"PATCH", "/issue/TWO-1", `{"status":"DONE"}`},
		{"POST", "/issue/TWO-1/comment", `{"body":"x"}`},
		{"GET", "/results/assignment-2", ""},
		{"GET", "/results/..%2Fissues%2FTWO-1", ""},
		{"GET", "/mission/mission-2", ""},
		{"GET", "/mission/x%3Fcrew_id=crew-2", ""},
		{"POST", "/mission/mission-2/start", ""},
		{"GET", "/keeper/request/keeper-2", ""},
		{"POST", "/keeper/request", `{"credential_id":"credential-2","intent":"I need this credential for the release","requesting_agent_id":"agent-two","requesting_crew_id":"crew-2"}`},
		{"GET", "/credentials", ""},
		{"GET", "/credentials?crew_id=crew-2", ""},
		{"GET", "/standup?crew_id=crew-2", ""},
		{"GET", "/connections/two/messages", ""},
		{"GET", "/connections/two/files?path=.", ""},
		{"GET", "/connections/two/files?path=../../crew-2", ""},
		{"POST", "/connections/two/message", `{"content":"x"}`},
		{"POST", "/assign", `{"target":"two","crew":"two","task":"x"}`},
		{"POST", "/query", `{"target":"two","crew":"two","question":"x","chat_id":"chat-2"}`},
		{"POST", "/escalate", `{"reason":"x","chat_id":"chat-2","crew_id":"crew-2"}`},
		{"GET", "/crews", ""},
	} {
		rr := call(p.method, p.path, p.body)
		t.Logf("%s %s -> %d %.160s", p.method, p.path, rr.Code, strings.TrimSpace(rr.Body.String()))
		if strings.Contains(rr.Body.String(), marker) {
			t.Errorf("%s %s returned crew-2 data: %d %s", p.method, p.path, rr.Code, rr.Body)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM mission_comments WHERE mission_id='issue-2' AND id<>'comment-2') + (SELECT COUNT(*) FROM missions WHERE id IN ('issue-2','mission-2') AND status NOT IN ('TODO','PLANNING')) + (SELECT COUNT(*) FROM escalations WHERE chat_id='chat-2') + (SELECT COUNT(*) FROM assignments WHERE id<>'assignment-2')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("crew-1 changed crew-2: %d %v", n, err)
	}
}
