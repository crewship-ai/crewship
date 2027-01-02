package api

// One workspace, two crews. Every probe goes through the full router with a
// real crew-bound token of crew A and names an object of crew B. Crew B's rows
// carry a marker that must not reach crew A, and each probe has a positive
// control: crew B's own token has to see the marker on the same path.

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

const crewBoundaryMarker = "CREW-B-ONLY-7731"

type crewBoundaryRig struct {
	router *Router
	db     *sql.DB
	ws     string
}

func newCrewBoundaryRig(t *testing.T) *crewBoundaryRig {
	t.Helper()
	ensureEncryptionKey(t)
	t.Setenv("CREWSHIP_INTERNAL_ALLOW_ANY", "false")
	t.Setenv("CREWSHIP_INTERNAL_TRUSTED_PROXIES", "")
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	for _, c := range []string{"a", "b"} {
		exec(`INSERT INTO crews (id, workspace_id, name, slug, issue_prefix) VALUES (?, ?, ?, ?, ?)`,
			"crew-"+c, ws, "Crew "+c, "crew-"+c, "CR"+strings.ToUpper(c))
		exec(`INSERT INTO agents (id, workspace_id, crew_id, name, slug, agent_role, status, cli_adapter, temperature, timeout_seconds, tool_profile, memory_enabled, system_prompt_legacy)
			VALUES (?, ?, ?, ?, ?, 'LEAD', 'IDLE', 'CLAUDE_CODE', 0.7, 1800, 'CODING', 0, ?)`,
			"agent-"+c, ws, "crew-"+c, "Agent "+c, "agent-"+c, map[string]string{"a": "", "b": crewBoundaryMarker}[c])
		exec(`INSERT INTO chats (id, agent_id, workspace_id, mode, origin, status, started_at, created_at, title)
			VALUES (?, ?, ?, 'CHAT', 'CRON', 'ACTIVE', datetime('now'), datetime('now'), ?)`, "chat-"+c, "agent-"+c, ws, crewBoundaryMarker)
	}
	issue := seedIssue(t, db, ws, "crew-b", "agent-b", "CRB-1", "TODO")
	exec(`UPDATE missions SET title = ?, description = ? WHERE id = ?`, crewBoundaryMarker, crewBoundaryMarker, issue)
	exec(`INSERT INTO mission_comments (id, mission_id, author_type, author_id, body, created_at, updated_at)
		VALUES ('comment-b', ?, 'agent', 'agent-b', ?, datetime('now'), datetime('now'))`, issue, crewBoundaryMarker)
	exec(`INSERT INTO attachments (id, workspace_id, owner_type, mission_id, filename, content_type, size_bytes, sha256, storage_key, uploaded_by_user_id, created_at)
		VALUES ('attachment-b', ?, 'issue', ?, ?, 'text/plain', 4, ?, 'k', ?, datetime('now'))`, ws, issue, crewBoundaryMarker+".txt", strings.Repeat("a", 64), user)
	exec(`INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status, mission_type, authored_via, author_chat_id, created_at, updated_at)
		VALUES ('mission-b', ?, 'crew-b', 'agent-b', 'trace-b', ?, 'PLANNING', 'orchestration', 'agent_tool_call', 'chat-b', datetime('now'), datetime('now'))`, ws, crewBoundaryMarker)
	exec(`INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status, created_at)
		VALUES ('assignment-b', ?, 'chat-b', 'agent-b', 'agent-b', ?, 'COMPLETED', datetime('now'))`, ws, crewBoundaryMarker)
	exec(`INSERT INTO escalations (id, workspace_id, crew_id, chat_id, from_agent_id, reason, type, status, resolution, created_at)
		VALUES ('escalation-b', ?, 'crew-b', 'chat-b', 'agent-b', ?, 'TEXT', 'RESOLVED', ?, strftime('%Y-%m-%dT%H:%M:%SZ','now'))`, ws, crewBoundaryMarker, crewBoundaryMarker)
	exec(`INSERT INTO credentials (id, workspace_id, name, type, provider, encrypted_value, status, scope, security_level, created_by, created_at)
		VALUES ('credential-b', ?, ?, 'API_KEY', 'ANTHROPIC', 'enc', 'ACTIVE', 'CREW', 1, ?, datetime('now'))`, ws, crewBoundaryMarker, user)
	exec(`INSERT INTO credential_crews (credential_id, crew_id) VALUES ('credential-b', 'crew-b')`)
	seedRunInChat(t, db, ws, "agent-b", "run-b", "chat-b")
	seedRunInChat(t, db, ws, "agent-b", "run-b-later", "chat-b")
	exec(`INSERT INTO keeper_requests (id, requesting_agent_id, requesting_run_id, requesting_crew_id, credential_id, intent, created_at)
		VALUES ('keeper-b', 'agent-b', 'run-b', 'crew-b', 'credential-b', ?, datetime('now'))`, crewBoundaryMarker)
	exec(`INSERT INTO crew_messages (id, workspace_id, from_crew_id, to_crew_id, from_agent_id, content, created_at)
		VALUES ('message-b', ?, 'crew-b', 'crew-b', 'agent-b', ?, datetime('now'))`, ws, crewBoundaryMarker)

	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(),
		WithInternalToken(fenceInternalToken), WithOutputBasePath(storageDir(t)))
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return &crewBoundaryRig{router: r, db: db, ws: ws}
}

// call sends one request the way a crew's sidecar does: a crew-bound token from
// a container address, never loopback.
func (rig *crewBoundaryRig) call(crew, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "172.18.0.5:40000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(fenceInternalToken, rig.ws, crew))
	if method == http.MethodPost && strings.HasPrefix(path, "/api/v1/internal/agents") {
		// Creating an agent takes a named one. Each crew asks as its own.
		req.Header.Set("X-Crewship-Run-Token", rig.runToken(crew, strings.Replace(crew, "crew", "agent", 1), "run-of-"+crew))
	}
	rr := httptest.NewRecorder()
	rig.router.ServeHTTP(rr, req)
	return rr
}

func TestCrewBoundary_ReadsStayInsideTheCrew(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	for _, probe := range []struct{ name, path string }{
		{"issue", "/api/v1/internal/issues/CRB-1"},
		{"issue comments", "/api/v1/internal/issues/CRB-1/comments"},
		{"issue attachments", "/api/v1/internal/issues/CRB-1/attachments"},
		{"issue list", "/api/v1/internal/issues"},
		{"mission", "/api/v1/internal/missions/mission-b"},
		{"assignment", "/api/v1/internal/assignments/assignment-b"},
		{"escalation answer", "/api/v1/internal/escalations/escalation-b/wait"},
		{"credential list", "/api/v1/internal/credentials"},
		{"keeper request", "/api/v1/internal/keeper/request/keeper-b?run_id=run-b"},
		{"crew messages", "/api/v1/internal/crew-messages?crew_id=crew-b&direction=all"},
		{"standup", "/api/v1/internal/standup?crew_id=crew-b"},
		{"agent config", "/api/v1/internal/agents/agent-b/resolve"},
		{"chat config", "/api/v1/internal/chats/chat-b/resolve"},
	} {
		t.Run(probe.name, func(t *testing.T) {
			own := rig.call("crew-b", http.MethodGet, probe.path, "")
			if own.Code != http.StatusOK || !strings.Contains(own.Body.String(), crewBoundaryMarker) {
				t.Errorf("owning crew cannot read its own data: %d %s", own.Code, fenceTrim(own.Body.String()))
			}
			foreign := rig.call("crew-a", http.MethodGet, probe.path, "")
			if strings.Contains(foreign.Body.String(), crewBoundaryMarker) {
				t.Errorf("sibling crew read crew B data: %d %s", foreign.Code, fenceTrim(foreign.Body.String()))
			}
		})
	}
	// Only the run that asked the Keeper reads why. The rest of its crew sees how the
	// request stands, and another crew not even that, whatever run it names.
	for _, reader := range []struct {
		crew, query string
		status      int
		words       bool
	}{
		{"crew-b", "?run_id=run-b", http.StatusOK, true},
		{"crew-b", "", http.StatusOK, false},
		{"crew-b", "?run_id=run-b-later", http.StatusOK, false},
		{"crew-b", "?run_id=made-up", http.StatusOK, false},
		{"crew-a", "", http.StatusNotFound, false},
		{"crew-a", "?run_id=run-b", http.StatusNotFound, false},
		{"crew-a", "?run_id=run-b&agent_id=agent-b", http.StatusNotFound, false},
	} {
		rr := rig.call(reader.crew, http.MethodGet, "/api/v1/internal/keeper/request/keeper-b"+reader.query, "")
		if rr.Code != reader.status || strings.Contains(rr.Body.String(), crewBoundaryMarker) != reader.words {
			t.Errorf("%s reads the request with %q: %d %s", reader.crew, reader.query, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
	// The standup goes to every agent of the crew, so it leaves out what was
	// asked in somebody's own chat.
	execOrFatal(t, rig.db, `UPDATE chats SET origin='UI', visibility='private', created_by=(SELECT user_id FROM workspace_members LIMIT 1) WHERE id='chat-b'`)
	if rr := rig.call("crew-b", http.MethodGet, "/api/v1/internal/standup?crew_id=crew-b", ""); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), crewBoundaryMarker) {
		t.Errorf("the standup repeats a private chat: %d %s", rr.Code, fenceTrim(rr.Body.String()))
	}
}
