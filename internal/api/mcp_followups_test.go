package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/manifest"
)

// A MANAGER reads args and variables as [redacted]. That is not a difference
// from the manifest: the plan says it cannot compare, and applying a file the
// MANAGER just applied works.
func TestManifestApply_ManagerAppliesIntegrationTwice(t *testing.T) {
	s := newManifestServer(t)
	mustExec(t, s.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('cscopecrew000000000000001', ?, 'Solo', 'solo')`, manifestFieldsWorkspace)
	mustExec(t, s.db, `UPDATE workspace_members SET role = 'MANAGER'`)
	const doc = `
apiVersion: crewship/v1
kind: Integration
metadata: {name: NAME, slug: NAME}
spec: {scope: crew, crew_slug: solo, transport: stdio, command: server, args: [--mode, fast], env: {MODE: production}, env_mapping: {TOKEN: GH_TOKEN}}
`
	const remote = `
apiVersion: crewship/v1
kind: Integration
metadata: {name: remote, slug: remote}
spec: {scope: crew, crew_slug: solo, transport: streamable-http, endpoint: "https://mcp.example.com/mcp?team=synthetic"}
`
	b := s.bundle(t, s.parse(strings.ReplaceAll(doc, "NAME", "tool")), s.parse(remote))
	s.apply(t, b)
	plan := s.apply(t, b)
	s.wantUnchanged(t, b)
	text := ""
	for _, item := range plan.Items {
		text += item.Line() + "\n"
	}
	if !strings.Contains(text, "args, env not compared: your role cannot read it") || !strings.Contains(text, "endpoint not compared: your role cannot read it") || strings.Contains(text, "lost") || plan.NotCompared() != 2 {
		t.Errorf("plan:\n%s", text)
	}
	// What the MANAGER can read still differs, and is still refused.
	changed := s.parse(strings.NewReplacer("NAME", "tool", "command: server", "command: other").Replace(doc))
	if _, err := manifest.Apply(context.Background(), manifest.NewClientFromCLI(s.client), s.bundle(t, changed), s.options()); err == nil || !strings.Contains(err.Error(), "OWNER or ADMIN") {
		t.Errorf("a changed command: %v", err)
	}
	// So do the parts of a hidden value that show: names, counts, the address.
	for _, change := range [][2]string{
		{"env: {MODE: production}", "env: {MODE: production, NEW_NAME: x}"},
		{"args: [--mode, fast]", "args: [--mode, fast, --more]"},
		{"mcp.example.com/mcp?", "other.example.com/mcp?"},
		{"mcp?team=synthetic", "mcp?group=synthetic"},
		{"mcp?team=synthetic", "v2?team=synthetic"},
	} {
		doc := strings.ReplaceAll(doc, "NAME, slug: NAME", "tool, slug: tool")
		if !strings.Contains(doc, change[0]) {
			doc = remote
		}
		plan, err := manifest.BuildPlan(context.Background(), manifest.NewClientFromCLI(s.client), s.bundle(t, s.parse(strings.Replace(doc, change[0], change[1], 1))), s.options())
		if err != nil {
			t.Fatal(err)
		}
		if plan.Refusal == nil {
			t.Errorf("%s is not seen as a change:\n%s", change[1], plan.Render())
		}
	}
	mustExec(t, s.db, `UPDATE workspace_members SET role = 'OWNER'`)
	s.wantUnchanged(t, b)
}

// A credential of exactly the referenced name goes before a newer one whose
// name only starts with it.
func TestResolveOneEnvVar_ExactNameFirst(t *testing.T) {
	db, wsID, userID := covMCPRig(t)
	for i, name := range []string{"gh-token", "GH_TOKEN_ADMIN", "gh-token-admin", "slack-client-id", "slack-oauth-abcde", "NPM_TOKEN", "npm-token-old"} {
		covSeedMCPCred(t, db, wsID, userID, fmt.Sprintf("cred-%d", i), name, "SECRET", covEnc(t, "value of "+name), nil)
		mustExec(t, db, `UPDATE credentials SET created_at = datetime('now', ?) WHERE id = ?`, fmt.Sprintf("+%d minutes", i), fmt.Sprintf("cred-%d", i))
	}
	mustExec(t, db, `UPDATE credentials SET type = 'OAUTH2', oauth_client_id = 'other-client' WHERE name = 'slack-oauth-abcde'`)
	scope := covMCPScope(wsID, "cred-0", "cred-1", "cred-2", "cred-3", "cred-4", "cred-5", "cred-6")
	for envVar, want := range map[string]string{"GH_TOKEN": "gh-token", "SLACK_CLIENT_ID": "slack-client-id", "NPM_TOKEN": "NPM_TOKEN"} {
		if entry, ok := resolveOneEnvVar(context.Background(), db, newTestLogger(), scope, envVar); !ok || entry.Value != "value of "+want {
			t.Errorf("%s = %q, want the credential %s", envVar, entry.Value, want)
		}
	}
}

// A ${NAME} reference that may not get its credential leaves the server without
// it. It stops a run that starts with the bare name in one case: the name is
// not assigned to the agent, and the credential called that is a Codex or
// Gemini login, allowed as the CLI's login file but refused to an MCP server.
func TestResolve_WhenAReferenceStopsTheRun(t *testing.T) {
	// Bound the number of unrelated grants the resolver must walk. Each
	// type gets its own database, with 60 distinct sets of fixture rows.
	for _, typ := range []string{"SECRET", "GENERIC_SECRET", "CLI_TOKEN", "API_KEY", "AI_CLI_TOKEN", "OAUTH2", "PROVIDER_LOGIN"} {
		t.Run(typ, func(t *testing.T) {
			testReferenceStopsRun(t, typ)
		})
	}
}

func testReferenceStopsRun(t *testing.T, typ string) {
	h, _, _, _ := covCfg2Rig(t)
	// Prepare the fixture statements once per type. Each combination still owns fresh
	// rows, and both spellings go through the full resolver.
	prepare := func(query string) func(*testing.T, ...any) {
		t.Helper()
		stmt, err := h.db.PrepareContext(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stmt.Close() })
		return func(t *testing.T, args ...any) {
			t.Helper()
			if _, err := stmt.ExecContext(t.Context(), args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	workspace := prepare(`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Test', ?)`)
	crew := prepare(`INSERT INTO crews (id, workspace_id, name, slug, network_mode, container_memory_mb, container_cpus)
		VALUES (?, ?, 'Crew', ?, 'free', 4096, 2.0)`)
	agent := prepare(`INSERT INTO agents (id, workspace_id, crew_id, name, slug, agent_role, status, cli_adapter, tool_profile, timeout_seconds, memory_enabled)
		VALUES (?, ?, ?, 'Agent', ?, 'AGENT', 'IDLE', 'CLAUDE_CODE', 'CODING', 1800, 0)`)
	credential := prepare(`INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status,
		oauth_client_id, oauth_client_secret_enc, oauth_token_url, oauth_refresh_token_enc, oauth_token_expires_at,
		created_by, created_at, updated_at)
		VALUES (?, ?, 'gh-token', ?, ?, 'ACTIVE', '', '', '', '', '', 'test-user-id', datetime('now'), datetime('now'))`)
	classify := prepare(`UPDATE credentials SET provider = ?, sensitivity = ? WHERE id = ?`)
	assign := prepare(`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES (?, ?, ?, ?, 1)`)
	clearServers := prepare(`DELETE FROM crew_mcp_servers`)
	server := prepare(`INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, command, env_json)
		VALUES ('m', ?, 'm', 'M', 'stdio', 'server', ?)`)
	value, combination := covEnc(t, "synthetic"), 0
	for _, provider := range []string{"NONE", "GITHUB", "OPENAI", "ANTHROPIC", "GOOGLE"} {
		for _, sensitivity := range []string{"STANDARD", "RESTRICTED", "SEALED"} {
			t.Run(provider+"/"+sensitivity, func(t *testing.T) {
				for _, assignedAs := range []string{"GH_TOKEN", "OTHER_NAME"} {
					for _, enforced := range []bool{false, true} {
						combination++
						id := func(kind string) string { return fmt.Sprintf("%s-%d", kind, combination) }
						wsID, credID := id("ws"), id("cred")
						crewID, agentID := id("crew"), id("agent")
						workspace(t, wsID, wsID)
						crew(t, crewID, wsID, crewID)
						agent(t, agentID, wsID, crewID, agentID)
						h.credDeliveryV2.Store(enforced)
						credential(t, credID, wsID, typ, value)
						classify(t, provider, sensitivity, credID)
						assign(t, id("ac"), agentID, credID, assignedAs)
						run := func(reference string) int {
							clearServers(t)
							server(t, crewID, `{"T":"`+reference+`"}`)
							return covCfg2Resolve(t, h, agentID).Code
						}
						login := (typ == "AI_CLI_TOKEN" || typ == "PROVIDER_LOGIN") && (provider == "OPENAI" || provider == "GOOGLE")
						want := login && assignedAs == "OTHER_NAME" && (enforced || sensitivity == "SEALED")
						bare, ref := run("GH_TOKEN"), run("${GH_TOKEN}")
						if got := bare == http.StatusOK && ref != bare; got != want {
							t.Errorf("assigned as %s, enforced %v: bare name %d, reference %d", assignedAs, enforced, bare, ref)
						}
					}
				}
			})
		}
	}
}

// A credential whose name only starts like the reference stands in for it, and
// the run's activity says so without the name, which not everyone may see. It
// does not stand in for one that exists but is out of this agent's reach:
// taking a credential away must not hand out another.
func TestMCPReference_StandIn(t *testing.T) {
	const own = `(SELECT id FROM credentials WHERE name = 'gh-token')`
	for name, tc := range map[string]struct {
		change  []string
		standIn bool
	}{
		"never existed":      {[]string{`UPDATE credentials SET name = 'unrelated' WHERE id = ` + own, `DELETE FROM agent_credentials WHERE env_var_name = 'OWN_NAME'`}, true},
		"unassigned":         {[]string{`DELETE FROM agent_credentials WHERE env_var_name = 'OWN_NAME'`}, false},
		"invalid":            {[]string{`UPDATE credentials SET status = 'EXPIRED' WHERE id = ` + own}, false},
		"deleted":            {[]string{`UPDATE credentials SET deleted_at = datetime('now') WHERE id = ` + own}, false},
		"assignment expired": {[]string{`UPDATE agent_credentials SET env_var_name = 'GH_TOKEN', expires_at = '2020-01-01T00:00:00Z' WHERE env_var_name = 'OWN_NAME'`, `UPDATE credentials SET name = 'github-main' WHERE id = ` + own}, false},
		"binding invalid": {[]string{`DELETE FROM agent_credentials WHERE env_var_name = 'OWN_NAME'`,
			`INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope) SELECT 'b1', workspace_id, id, 'GH_TOKEN', 'WORKSPACE' FROM credentials WHERE id = ` + own,
			`UPDATE credentials SET name = 'github-main', status = 'EXPIRED' WHERE id = ` + own}, false},
	} {
		t.Run(name, func(t *testing.T) {
			eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
				// The agent has gh-token-admin and gh-token, neither as GH_TOKEN.
				mustExec(t, s.db, `UPDATE credentials SET name = 'gh-token-admin' WHERE name = 'GH_TOKEN'`)
				mustExec(t, s.db, `UPDATE agent_credentials SET env_var_name = 'ADMIN_NAME'`)
				mustExec(t, s.db, `INSERT INTO credentials (id, workspace_id, name, type, provider, encrypted_value, status, created_by) VALUES ('own', ?, 'gh-token', 'CLI_TOKEN', 'GITHUB', ?, 'ACTIVE', 'test-user-id')`, manifestFieldsWorkspace, covEnc(t, "synthetic-own-value"))
				mustExec(t, s.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('own', ?, 'own', 'OWN_NAME', 1)`, s.agentID)
				run := s.runAgent(t, "env-agent")
				if !slices.Contains(run.env, "GH_TOKEN=synthetic-own-value") || len(run.notices) != 0 {
					t.Fatalf("before: notices %q", run.notices)
				}
				for _, change := range tc.change {
					mustExec(t, s.db, change)
				}
				run = s.runAgent(t, "env-agent")
				var standIn string
				if err := s.db.QueryRow(`SELECT id FROM credentials WHERE name = 'gh-token-admin'`).Scan(&standIn); err != nil {
					t.Fatal(err)
				}
				if got := slices.Contains(run.env, "GH_TOKEN="+mcpEnvSecret); got != tc.standIn {
					t.Errorf("gh-token-admin stands in: %v, want %v", got, tc.standIn)
				}
				text := strings.Join(run.notices, "")
				if len(run.notices) != 1 || !strings.Contains(text, "${GH_TOKEN}") || strings.Contains(text, standIn) != tc.standIn || strings.Contains(text, "assign it to the agent as GH_TOKEN") != tc.standIn || strings.Contains(text, "gh-token") || strings.Contains(text, "synthetic") {
					t.Errorf("notices: %q", run.notices)
				}
			})
		})
	}
}

// A JSON server in the place of an integration whose name differs only in
// case runs instead of it, not next to it.
func TestMCPJSON_ReplacedIntegrationStaysOut(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		if code, text := s.set(t, s.crew(), `{"Bundled":{"command":"fake-command","cwd":"/work"}}`); code != http.StatusOK {
			t.Fatalf("set: %d %s", code, text)
		}
		s.wantRun(t, []string{"Bundled", "fake-command"}, []string{"bundled"})
	})
}

// With the MCP gateway on, an HTTP integration goes before the JSON server of
// its name; for that it has to arrive under the same name. A stdio one is not
// served by the gateway and stays out, as with the gateway off.
func TestMCPJSON_ReplacedIntegrationUnderGateway(t *testing.T) {
	for _, transport := range []string{"streamable-http", "stdio"} {
		for _, gateway := range []bool{false, true} {
			h, _, crewID, agentID := covCfg2Rig(t)
			h.mcpGatewayV1.Store(gateway)
			mustExec(t, h.db, `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint, command) VALUES ('m', ?, 'docs', 'Docs', ?, 'https://mcp.example.com', 'other-command')`, crewID, transport)
			mustExec(t, h.db, `UPDATE crews SET mcp_config_json = '{"mcpServers":{"Docs":{"command":"fake-command"}},"replacesIntegrations":{"Docs":["m"]}}' WHERE id = ?`, crewID)
			var run struct {
				Servers []struct{ Name string } `json:"mcp_servers"`
			}
			if err := json.Unmarshal(covCfg2Resolve(t, h, agentID).Body.Bytes(), &run); err != nil {
				t.Fatal(err)
			}
			want := "[]"
			if gateway && transport == "streamable-http" {
				want = "[{Docs}]"
			}
			if got := fmt.Sprint(run.Servers); got != want {
				t.Errorf("%s, gateway %v: %s", transport, gateway, got)
			}
		}
	}
}

// Only a name that is taken is a conflict; any other failure is the server's.
func TestCreateIntegration_ConflictOnlyForTheName(t *testing.T) {
	for _, table := range []string{"crew_mcp_servers", "workspace_mcp_servers"} {
		t.Run(table, func(t *testing.T) {
			eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
				path := s.crew() + "/integrations"
				if table == "workspace_mcp_servers" {
					path = "/api/v1/integrations"
				}
				create := func(name string) (int, string) {
					resp, err := s.client.Post(path, map[string]any{"name": name, "transport": "stdio", "command": "other"})
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					raw, _ := io.ReadAll(resp.Body)
					return resp.StatusCode, string(raw)
				}
				if code, text := create("once"); code != http.StatusCreated {
					t.Fatalf("create: %d %s", code, text)
				}
				if code, text := create("once"); code != http.StatusConflict {
					t.Errorf("the same name: %d %s", code, text)
				}
				mustExec(t, s.db, `CREATE TRIGGER broken BEFORE INSERT ON `+table+` BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
				if code, text := create("free"); code != http.StatusInternalServerError || strings.Contains(text, "synthetic") {
					t.Errorf("another failure: %d %s", code, text)
				}
			})
		})
	}
}

// <variable>_<FIELD> belongs to the credential whose field it is: delivered, it
// is in the agent's environment already; out of reach, nothing stands in.
func TestMCPReference_CredentialField(t *testing.T) {
	const app = `(SELECT id FROM credentials WHERE name = 'app-login')`
	for name, tc := range map[string]struct {
		change  string
		notices int
	}{
		"delivered":        {"", 0},
		"assigned expired": {`UPDATE credentials SET status = 'EXPIRED' WHERE id = ` + app, 1},
		"bound expired": {`INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope) SELECT 'b1', workspace_id, id, 'GH_APP', 'WORKSPACE' FROM credentials WHERE id = ` + app + `;
			DELETE FROM agent_credentials WHERE env_var_name = 'GH_APP'; UPDATE credentials SET status = 'EXPIRED' WHERE id = ` + app, 1},
		"named, unassigned": {`UPDATE credentials SET name = 'gh-app' WHERE id = ` + app + `; DELETE FROM agent_credentials WHERE env_var_name = 'GH_APP'`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
				mustExec(t, s.db, `UPDATE credentials SET name = 'gh-app-token-admin' WHERE name = 'GH_TOKEN'`)
				mustExec(t, s.db, `UPDATE agent_credentials SET env_var_name = 'ADMIN_NAME'`)
				mustExec(t, s.db, `INSERT INTO credentials (id, workspace_id, name, type, provider, encrypted_value, status, created_by) VALUES ('app', ?, 'app-login', 'CLI_TOKEN', 'GITHUB', ?, 'ACTIVE', 'test-user-id')`, manifestFieldsWorkspace, covEnc(t, "synthetic-own-value"))
				mustExec(t, s.db, `INSERT INTO credential_fields (credential_id, key, encrypted_value, is_secret) VALUES ('app', 'token', ?, 1)`, covEnc(t, "synthetic-field-value"))
				mustExec(t, s.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('app', ?, 'app', 'GH_APP', 1)`, s.agentID)
				if code, text := s.set(t, s.crew(), `{"field":{"command":"fake-command","cwd":"/work","env":{"T":"${GH_APP_TOKEN}"}}}`); code != http.StatusOK {
					t.Fatalf("set: %d %s", code, text)
				}
				if tc.change != "" {
					mustExec(t, s.db, tc.change)
				}
				run := s.runAgent(t, "env-agent")
				if slices.Contains(run.env, "GH_APP_TOKEN="+mcpEnvSecret) {
					t.Error("another credential stands in for the field")
				}
				if got := slices.Contains(run.env, "GH_APP_TOKEN=synthetic-field-value"); got != (tc.notices == 0) {
					t.Errorf("field delivered: %v", got)
				}
				var about int
				for _, notice := range run.notices {
					if strings.Contains(notice, "${GH_APP_TOKEN}") {
						about++
					}
				}
				if about != tc.notices {
					t.Errorf("notices: %q", run.notices)
				}
			})
		})
	}
}

// A name is checked and taken in one transaction: a request that waits for
// another one to finish sees the name that one took.
func TestMCPNames_CheckedWithTheWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		role, first string
		request     func(t *testing.T, s mcpJSONServer) (int, string)
		status      int
		stored      string // of the crew's config
	}{
		"integration after JSON": {"MANAGER", `UPDATE crews SET mcp_config_json = '{"mcpServers":{"raced":{"command":"fake-command"}}}'`, func(t *testing.T, s mcpJSONServer) (int, string) {
			resp, err := s.client.Post(s.crew()+"/integrations", map[string]any{"name": "raced", "transport": "stdio", "command": "other"})
			if err != nil {
				t.Error(err)
				return 0, ""
			}
			defer resp.Body.Close()
			return resp.StatusCode, ""
		}, http.StatusForbidden, ""},
		"agent JSON after integration": {"MANAGER", `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, command) SELECT 'raced-id', id, 'raced', 'Raced', 'stdio', 'other' FROM crews`, func(t *testing.T, s mcpJSONServer) (int, string) {
			return s.set(t, s.agent(), `{"raced":{"command":"fake-command"}}`)
		}, http.StatusForbidden, ""},
		"crew JSON after integration": {"OWNER", `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, command) SELECT 'raced-id', id, 'raced', 'Raced', 'stdio', 'other' FROM crews`, func(t *testing.T, s mcpJSONServer) (int, string) {
			return s.set(t, s.crew(), `{"raced":{"command":"fake-command"}}`)
		}, http.StatusOK, "raced-id"},
	} {
		t.Run(name, func(t *testing.T) {
			eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
				s.role(t, tc.role)
				tx, err := s.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.Exec(tc.first); err != nil {
					t.Fatal(err)
				}
				type answer struct {
					status int
					text   string
				}
				done := make(chan answer, 1)
				go func() {
					status, text := tc.request(t, s)
					done <- answer{status, text}
				}()
				time.Sleep(500 * time.Millisecond) // until it waits for the write lock
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				got := <-done
				if got.status != tc.status {
					t.Errorf("status = %d, want %d: %s", got.status, tc.status, got.text)
				}
				var stored string
				if err := s.db.QueryRow(`SELECT COALESCE(mcp_config_json, '') FROM crews WHERE id = ?`, s.crewID).Scan(&stored); err != nil {
					t.Fatal(err)
				}
				if tc.stored != "" && !strings.Contains(stored, tc.stored) {
					t.Errorf("the config does not name the integration it replaces: %s", stored)
				}
			})
		})
	}
}
