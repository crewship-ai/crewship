package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A MANAGER changes the settings, persona, skills and integrations of an agent
// they may edit, and of no other; a crew's persona only as a member of the
// crew. What is stored is checked after each call, refused ones included.
func TestOnlyAgentEditorsChangeWhatTheAgentIsToldAndGiven(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew_editors", ws, "Eng", "eng")
	base := t.TempDir()
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithOutputBasePath(base))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	tokens := map[string]string{
		"plain":      seedRoleMemberToken(t, db, ws, "plain", "MEMBER", "editplain000000000000000"),
		"outsider":   seedRoleMemberToken(t, db, ws, "outsider", "MANAGER", "editoutsider000000000000"),
		"member":     seedRoleMemberToken(t, db, ws, "member", "MANAGER", "editmember00000000000000"),
		"creator":    seedRoleMemberToken(t, db, ws, "creator", "MANAGER", "editcreator0000000000000"),
		"crew-admin": seedRoleMemberToken(t, db, ws, "crew-admin", "MANAGER", "editcrewadmin00000000000"),
		"admin":      seedRoleMemberToken(t, db, ws, "admin", "ADMIN", "editadmin000000000000000"),
	}
	mustExec(t, db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('m0',?,'plain'),('m1',?,'member')`, crew, crew)
	mustExec(t, db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('m2',?,'crew-admin','ADMIN')`, crew)
	mustExec(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug,created_by_user_id) VALUES('a1',?,?,'A','writer','creator')`, crew, ws)
	mustExec(t, db, `INSERT INTO skills(id,name,slug,display_name,description,workspace_id) VALUES('sk1','one','one','One','d',?),('sk2','two','two','Two','d',?)`, ws, ws)
	mustExec(t, db, `INSERT INTO crew_mcp_servers(id,crew_id,name,display_name,transport,command) VALUES('srv1',?,'s1','S1','stdio','x'),('srv2',?,'s2','S2','stdio','x')`, crew, crew)

	paths := NewPersonaHandler(db, newTestLogger(), base, nil)
	agentFile := filepath.Join(paths.agentMemoryDir(crew, "writer"), "PERSONA.md")
	crewFile := filepath.Join(paths.crewSharedMemoryDir(crew), "PERSONA.md")
	reset := func() {
		t.Helper()
		for _, file := range []string{agentFile, crewFile} {
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, q := range []string{
			`DELETE FROM agent_skills`, `DELETE FROM agent_mcp_bindings`,
			`DELETE FROM audit_logs WHERE action='persona.suggest_pending'`,
			`UPDATE agents SET role_title='Old' WHERE id='a1'`,
			`INSERT INTO agent_skills(id,agent_id,skill_id) VALUES('as1','a1','sk1')`,
			`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,enabled) VALUES('b1','a1','srv1','crew',1)`,
		} {
			mustExec(t, db, q)
		}
	}
	read := func(file string) func() string {
		return func() string {
			got, err := os.ReadFile(file)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(got))
		}
	}
	query := func(q string) func() string {
		return func() (got string) {
			t.Helper()
			if err := db.QueryRow(q).Scan(&got); err != nil {
				t.Fatal(err)
			}
			return got
		}
	}
	title := query(`SELECT role_title FROM agents WHERE id='a1'`)
	skills := query(`SELECT COALESCE(group_concat(skill_id),'') FROM (SELECT skill_id FROM agent_skills WHERE agent_id='a1' ORDER BY skill_id)`)
	bindings := query(`SELECT COALESCE(group_concat(mcp_server_id||':'||enabled),'') FROM (SELECT * FROM agent_mcp_bindings WHERE agent_id='a1' ORDER BY mcp_server_id)`)
	proposals := query(`SELECT COUNT(*) FROM audit_logs WHERE action='persona.suggest_pending' AND entity_id='a1'`)

	agentEditors := map[string]bool{"creator": true, "crew-admin": true, "admin": true}
	crewReach := map[string]bool{"member": true, "crew-admin": true, "admin": true}
	for _, route := range []struct {
		method, path, body string
		allowed            map[string]bool
		code               int
		state              func() string
		before, after      string
	}{
		{"PATCH", "agents/a1", `{"role_title":"New"}`, agentEditors, 200, title, "Old", "New"},
		{"PUT", "agents/a1/persona", `{"content":"new"}`, agentEditors, 200, read(agentFile), "old", "new"},
		{"DELETE", "agents/a1/persona", ``, agentEditors, 204, read(agentFile), "old", ""},
		{"POST", "agents/a1/persona/suggest", `{"content":"new"}`, agentEditors, 200, proposals, "0", "1"},
		{"POST", "agents/a1/skills", `{"skill_id":"sk2"}`, agentEditors, 201, skills, "sk1", "sk1,sk2"},
		{"DELETE", "agents/a1/skills/sk1", ``, agentEditors, 204, skills, "sk1", ""},
		{"POST", "agents/a1/integrations", `{"mcp_server_id":"srv2","mcp_server_scope":"crew"}`, agentEditors, 201, bindings, "srv1:1", "srv1:1,srv2:1"},
		{"PATCH", "agents/a1/integrations/b1", `{"enabled":false}`, agentEditors, 200, bindings, "srv1:1", "srv1:0"},
		{"DELETE", "agents/a1/integrations/b1", ``, agentEditors, 200, bindings, "srv1:1", ""},
		{"PUT", "crews/" + crew + "/persona", `{"content":"new"}`, crewReach, 200, read(crewFile), "old", "new"},
		{"DELETE", "crews/" + crew + "/persona", ``, crewReach, 204, read(crewFile), "old", ""},
	} {
		for who, token := range tokens {
			reset()
			if got := route.state(); got != route.before {
				t.Fatalf("%s %s starts from %q, want %q", route.method, route.path, got, route.before)
			}
			req := httptest.NewRequest(route.method, "/api/v1/"+route.path+"?workspace_id="+ws, strings.NewReader(route.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			code, state := http.StatusForbidden, route.before
			if route.allowed[who] {
				code, state = route.code, route.after
			}
			if got := route.state(); rr.Code != code || got != state {
				t.Errorf("%s %s by %s: %d %s, stored %q; want %d and %q", route.method, route.path, who, rr.Code, rr.Body, got, code, state)
			}
		}
	}
}

// Every changing route with /agents/{agentId} in its path, with who it is for.
// Written by hand, so a new one has to be placed here by a person. It says
// nothing about routes that change an agent without naming it in the path, such
// as a skill import: agent_inputs_test.go covers the ones known. "agent-editor" is the
// one rule for changing an agent; the others change something else, or are kept
// to OWNER and ADMIN.
//
// The internal API (/api/v1/internal) is not here: the server and an agent's
// own sidecar call it with the internal token, not a person. It creates agents
// under the crew's autonomy policy and has no route that edits one.
var agentRouteRoles = map[string]string{
	"PATCH /api/v1/agents/{agentId}":                               roleAgentEditor,
	"DELETE /api/v1/agents/{agentId}":                              roleAgentEditor,
	"PUT /api/v1/agents/{agentId}/restricted-execution":            roleAgentEditor,
	"PUT /api/v1/agents/{agentId}/persona":                         roleAgentEditor,
	"DELETE /api/v1/agents/{agentId}/persona":                      roleAgentEditor,
	"POST /api/v1/agents/{agentId}/persona/suggest":                roleAgentEditor,
	"POST /api/v1/agents/{agentId}/skills":                         roleAgentEditor,
	"DELETE /api/v1/agents/{agentId}/skills/{skillId}":             roleAgentEditor,
	"POST /api/v1/agents/{agentId}/integrations":                   roleAgentEditor,
	"PATCH /api/v1/agents/{agentId}/integrations/{integrationId}":  roleAgentEditor,
	"DELETE /api/v1/agents/{agentId}/integrations/{integrationId}": roleAgentEditor,
	"PUT /api/v1/agents/{agentId}/avatar":                          roleAgentEditor,
	"DELETE /api/v1/agents/{agentId}/avatar":                       roleAgentEditor,
	"POST /api/v1/agents/{agentId}/webhook-secret/rotate":          roleAgentEditor,
	"POST /api/v1/agents/{agentId}/webhook-secret/confirm":         roleAgentEditor,
	"DELETE /api/v1/agents/{agentId}/webhook-secret/previous":      roleAgentEditor,

	// OWNER and ADMIN only.
	"POST /api/v1/agents/{agentId}/credentials":                  roleManage,
	"DELETE /api/v1/agents/{agentId}/credentials/{assignmentId}": roleManage,
	"PATCH /api/v1/agents/{agentId}/learning":                    roleManage,
	"PUT /api/v1/agents/{agentId}/approval-owner":                roleManage,
	"DELETE /api/v1/agents/{agentId}/approval-owner":             roleManage,
	"POST /api/v1/integrations/composio/agents/{agentId}/bind":   roleManage,
	"DELETE /api/v1/integrations/composio/agents/{agentId}/bind": roleManage,

	// The life of a temporary hire and stopping a run: MANAGER work on the
	// crew, not a change of what the agent is.
	"POST /api/v1/agents/{agentId}/rehire":       roleCreate,
	"POST /api/v1/agents/{agentId}/release":      roleCreate,
	"POST /api/v1/agents/{agentId}/approve-hire": roleCreate,
	"POST /api/v1/agents/{agentId}/stop":         roleCreate,

	// Memory has its own capability, files the reach of the crew, a channel
	// the rule of the channel.
	"POST /api/v1/agents/{agentId}/memory/entries":                         roleInline,
	"DELETE /api/v1/agents/{agentId}/memory/entries":                       roleInline,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/memory-saves":            roleInline,
	"DELETE /api/v1/agents/{agentId}/chats/{chatId}/memory-saves/{saveId}": roleInline,
	"PUT /api/v1/agents/{agentId}/files/save":                              roleInline,
	"DELETE /api/v1/notification-channels/{id}/agents/{agentId}":           roleInline,
	"DELETE /api/v1/conversations/{conversationId}/agents/{agentId}":       roleSelf,

	// The caller's own chats and what the agent remembers about them.
	"DELETE /api/v1/agents/{agentId}/peers/{userId}":                                         roleSelf,
	"PATCH /api/v1/agents/{agentId}/peers/{userId}":                                          roleSelf,
	"POST /api/v1/agents/{agentId}/chats":                                                    roleSelf,
	"POST /api/v1/agents/{agentId}/chats/start":                                              roleSelf,
	"POST /api/v1/agents/{agentId}/restricted-cli-chats":                                     roleSelf,
	"PATCH /api/v1/agents/{agentId}/chats/{chatId}":                                          roleSelf,
	"DELETE /api/v1/agents/{agentId}/chats/{chatId}":                                         roleSelf,
	"PUT /api/v1/agents/{agentId}/chats/{chatId}/read":                                       roleSelf,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/answer-again":                              roleSelf,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/edit-last":                                 roleSelf,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/shares":                                    roleSelf,
	"DELETE /api/v1/agents/{agentId}/chats/{chatId}/shares/{shareId}":                        roleSelf,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/content-requests/{requestId}":              roleSelf,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}":      roleSelf,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/attachments":                               roleCreate,
	"DELETE /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}":              roleCreate,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document":       roleSelf,
	"POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document/share": roleSelf,
}

func TestEveryChangingRouteUnderAnAgentPathIsClassified(t *testing.T) {
	r, err := NewRouter(setupTestDB(t), "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	r.RegisterSlidesHuman(true)
	registerGridCraftTestRoutes(r)
	seen := map[string]bool{}
	for _, route := range r.mutationRoutes {
		if !strings.Contains(route.Pattern, "/agents/{agentId}") {
			continue
		}
		key := route.Method + " " + route.Pattern
		seen[key] = true
		if want, listed := agentRouteRoles[key]; !listed {
			t.Errorf("%s (%s) is not listed: does it change the agent? Then it declares roleAgentEditor", key, route.Role)
		} else if route.Role != want {
			t.Errorf("%s declares %s, want %s", key, route.Role, want)
		}
	}
	for key := range agentRouteRoles {
		if !seen[key] {
			t.Errorf("%s is listed but not registered", key)
		}
	}
}
