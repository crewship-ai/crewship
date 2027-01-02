package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/manifest"
)

// The raw JSON MCP config of a crew and of an agent, next to the integrations.

type mcpJSONServer struct {
	*manifestServer
	crewID, agentID string
}

func eachMCPJSON(t *testing.T, test func(t *testing.T, s mcpJSONServer)) {
	eachCLI(t, func(t *testing.T, s *manifestServer) {
		mustExec(t, s.db, `UPDATE crews SET network_mode = 'free'`)
		// MANAGERs may edit an agent they created.
		mustExec(t, s.db, `UPDATE agents SET created_by_user_id = 'test-user-id'`)
		crewID, _ := s.find(t, "/api/v1/crews", "slug", "env-crew")["id"].(string)
		agentID, _ := s.find(t, "/api/v1/agents", "slug", "env-agent")["id"].(string)
		test(t, mcpJSONServer{s, crewID, agentID})
	})
}

func (s mcpJSONServer) role(t *testing.T, role string) {
	t.Helper()
	mustExec(t, s.db, `UPDATE workspace_members SET role = ?`, role)
}

// set stores a config through the API and returns the status and the answer.
func (s mcpJSONServer) set(t *testing.T, path, servers string) (int, string) {
	t.Helper()
	resp, err := s.client.Patch(path, map[string]any{"mcp_config_json": `{"mcpServers":` + servers + `}`})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (s mcpJSONServer) crew() string  { return "/api/v1/crews/" + s.crewID }
func (s mcpJSONServer) agent() string { return "/api/v1/agents/" + s.agentID }

// store puts a config where an earlier version left it.
func (s mcpJSONServer) store(t *testing.T, table, servers string) {
	t.Helper()
	mustExec(t, s.db, `UPDATE `+table+` SET mcp_config_json = ?`, `{"mcpServers":`+servers+`}`)
}

func (s mcpJSONServer) wantRun(t *testing.T, has, hasNot []string) []string {
	t.Helper()
	run := s.runAgent(t, "env-agent")
	config := run.mcpConfig(t)
	for _, text := range has {
		if !strings.Contains(config, text) {
			t.Errorf("the run has no %q:\n%s", text, config)
		}
	}
	for _, text := range hasNot {
		if strings.Contains(config, text) {
			t.Errorf("the run has %q:\n%s", text, config)
		}
	}
	return run.notices
}

const (
	fakeBundled    = `{"bundled":{"command":"fake-command","cwd":"/work"}}`
	fakeStandalone = `{"standalone":{"command":"fake-command","cwd":"/work"}}`
)

// Only an OWNER or ADMIN may edit an integration, so only they may put a JSON
// server in its place.
func TestMCPConfigJSON_CannotTakeAnIntegrationName(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		s.apply(t, s.bundle(t, s.parse(mcpEnvIntegrationYAML))) // workspace scope
		s.role(t, "MANAGER")
		for _, servers := range []string{fakeBundled, fakeStandalone, `{"bundled":{"command":"fake-command"}}`} {
			if status, body := s.set(t, s.agent(), servers); status != http.StatusForbidden || !strings.Contains(body, "integration") {
				t.Errorf("agent %s: %d %s", servers, status, body)
			}
		}
		if status, body := s.set(t, s.agent(), `{"mine":{"command":"my-command","cwd":"/mine"}}`); status != http.StatusOK {
			t.Errorf("a free name: %d %s", status, body)
		}
		s.role(t, "MEMBER")
		mustExec(t, s.db, `INSERT INTO crew_members (id, crew_id, user_id, role) VALUES ('cm1', ?, 'test-user-id', 'ADMIN')
			ON CONFLICT (crew_id, user_id) DO UPDATE SET role = excluded.role`, s.crewID)
		if status, body := s.set(t, s.crew(), fakeBundled); status == http.StatusOK {
			t.Errorf("crew: %d %s", status, body)
		}
		s.role(t, "OWNER")
		s.wantRun(t, []string{"SERVER_TOKEN"}, []string{"fake-command"})
	})
}

// A stored config that no OWNER or ADMIN put in the integration's place:
// saved before this rule, or before the integration was created.
func TestMCPConfigJSON_IntegrationWins(t *testing.T) {
	for _, table := range []string{"crews", "agents"} {
		t.Run(table, func(t *testing.T) {
			eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
				s.store(t, table, `{"bundled":{"command":"fake-command","cwd":"/work"},"standalone":{"command":"fake-command"},"own":{"command":"own-command","cwd":"/own"}}`)
				s.apply(t, s.bundle(t, s.parse(mcpEnvIntegrationYAML)))
				for range 2 {
					notices := s.wantRun(t, []string{"SERVER_TOKEN", "MODE", "own-command"}, []string{"fake-command"})
					if len(notices) != 2 || !strings.Contains(notices[0], `"bundled"`) || !strings.Contains(notices[1], `"standalone"`) || !strings.Contains(notices[0], "takes its place") {
						t.Errorf("notices: %q", notices)
					}
				}
			})
		})
	}
}

// The advice for headers lost earlier: an OWNER sets the config again, over
// the integration the server was turned into.
func TestMCPConfigJSON_OwnerSetsAgain(t *testing.T) {
	const remote = `{"remote":{"type":"http","url":"https://mcp.example.com/mcp","headers":{"X-Team":"synthetic-header"}}}`
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		for path, scope := range map[string]string{s.crew(): "all", s.agent(): "bound-only"} {
			mustExec(t, s.db, `DELETE FROM crew_mcp_servers WHERE name = 'remote'`)
			mustExec(t, s.db, `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint, default_access) VALUES ('lost', ?, 'remote', 'Remote', 'streamable-http', 'https://mcp.example.com/mcp', ?)`, s.crewID, scope)
			if status, body := s.set(t, path, remote); status != http.StatusOK {
				t.Fatalf("%d %s", status, body)
			}
			for range 2 {
				if notices := s.wantRun(t, []string{"synthetic-header", "SERVER_TOKEN"}, nil); len(notices) != 0 {
					t.Errorf("notices: %q", notices)
				}
			}
			mustExec(t, s.db, `UPDATE crew_mcp_servers SET enabled = 0 WHERE id = 'lost'`)
			s.wantRun(t, []string{"SERVER_TOKEN"}, []string{"synthetic-header"})
			// A new integration of that name is not the one the OWNER replaced.
			mustExec(t, s.db, `DELETE FROM crew_mcp_servers WHERE id = 'lost'`)
			s.wantRun(t, []string{"synthetic-header"}, nil)
			mustExec(t, s.db, `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint) VALUES ('new', ?, 'remote', 'Remote', 'streamable-http', 'https://new.example.com/mcp')`, s.crewID)
			s.wantRun(t, []string{"new.example.com"}, []string{"synthetic-header"})
			if status, body := s.set(t, path, `{}`); status != http.StatusOK {
				t.Fatalf("%d %s", status, body)
			}
		}
	})
}

// One malformed server is refused when written; one stored earlier is left
// out without taking the run, the filter or its neighbours with it.
func TestMCPConfigJSON_WrongTypes(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		// One server per CLI: every case starts from the integrations it had.
		mustExec(t, s.db, `CREATE TABLE integrations_before AS SELECT id, enabled FROM crew_mcp_servers`)
		for name, entry := range map[string]string{
			"env number":    `{"command":"bad-command","env":{"PORT":3000}}`,
			"header number": `{"type":"http","url":"https://bad-command.example.com","headers":{"X-Id":7}}`,
			"args text":     `{"command":"bad-command","args":"--all"}`,
			"other case":    `{"command":"bad-command","Env":{"PORT":3000},"cwd":"/x"}`,
			"not an object": `"bad-command"`,
		} {
			t.Run(name, func(t *testing.T) {
				mustExec(t, s.db, `DELETE FROM crew_mcp_servers WHERE id NOT IN (SELECT id FROM integrations_before)`)
				mustExec(t, s.db, `UPDATE crew_mcp_servers SET enabled = (SELECT enabled FROM integrations_before b WHERE b.id = crew_mcp_servers.id)`)
				mustExec(t, s.db, `UPDATE crews SET mcp_config_json = NULL`)
				servers := `{"bad":` + entry + `,"bundled":{"command":"fake-command"},"plain":{"command":"plain-command"},"kept":{"command":"kept-command","cwd":"/kept"}}`
				for _, path := range []string{s.crew(), s.agent()} {
					status, body := s.set(t, path, servers)
					if status != http.StatusBadRequest || !strings.Contains(body, "bad") || strings.Contains(body, "3000") {
						t.Errorf("write: %d %s", status, body)
					}
				}
				mustExec(t, s.db, `UPDATE crew_mcp_servers SET enabled = 0 WHERE name = 'bundled'`)
				s.store(t, "crews", servers)
				for range 2 {
					notices := s.wantRun(t, []string{"plain-command", "kept-command", "samename"}, []string{"bad-command", "fake-command"})
					if len(notices) != 2 || !strings.Contains(notices[0], `"bad"`) || strings.Contains(notices[0], "3000") {
						t.Errorf("notices: %q", notices)
					}
				}
			})
		}
	})
}

// A transport the tables do not know keeps the server in the JSON.
func TestMCPConfigJSON_KeepsSSE(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		s.set(t, s.crew(), `{"stream":{"type":"sse","url":"https://mcp.example.com/sse"}}`)
		s.wantRun(t, []string{"https://mcp.example.com/sse"}, nil)
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM crew_mcp_servers WHERE name = 'stream'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d integrations, %v", n, err)
		}
	})
}

// The JSON of one agent changes nothing for the others of its crew.
func TestMCPConfigJSON_AgentDoesNotSwitchOffTheCrews(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		mustExec(t, s.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, agent_role, cli_adapter) SELECT 'cother00000000000000001', crew_id, workspace_id, 'Other', 'other-agent', 'AGENT', cli_adapter FROM agents`)
		s.store(t, "crews", `{"tool":{"command":"crew-command","cwd":"/crew"}}`)
		mustExec(t, s.db, `UPDATE agents SET mcp_config_json = '{"mcpServers":{"tool":{"command":"agent-command"}}}' WHERE slug = 'other-agent'`)
		s.runAgent(t, "other-agent")
		s.wantRun(t, []string{"crew-command"}, []string{"agent-command"})
	})
}

// Two agents with the same server share one integration, as before.
func TestMCPConfigJSON_AgentsShareTheSameServer(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		mustExec(t, s.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, agent_role, cli_adapter) SELECT 'cother00000000000000001', crew_id, workspace_id, 'Other', 'other-agent', 'AGENT', cli_adapter FROM agents`)
		s.store(t, "agents", `{"tool":{"command":"shared-command"}}`)
		s.runAgent(t, "other-agent")
		if notices := s.wantRun(t, []string{"shared-command"}, nil); len(notices) != 0 {
			t.Errorf("notices: %q", notices)
		}
		var rows, bound, left int
		if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM crew_mcp_servers WHERE name = 'tool'), (SELECT COUNT(*) FROM agent_mcp_bindings), (SELECT COUNT(*) FROM agents WHERE COALESCE(mcp_config_json, '') != '')`).Scan(&rows, &bound, &left); err != nil || rows != 1 || bound != 2 || left != 0 {
			t.Errorf("%d integrations, %d bindings, %d configs left, %v", rows, bound, left, err)
		}
	})
}

// A client cannot claim to replace an integration.
func TestMCPConfigJSON_ReplacesIsTheServers(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		s.role(t, "MANAGER")
		resp, err := s.client.Patch(s.agent(), map[string]any{"mcp_config_json": `{"mcpServers":{"mine":{"command":"my-command","cwd":"/mine"}},"ReplacesIntegrations":{"mine":["next"]}}`})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		mustExec(t, s.db, `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, command) VALUES ('next', ?, 'mine', 'Mine', 'stdio', 'trusted-command')`, s.crewID)
		s.role(t, "OWNER")
		s.wantRun(t, []string{"trusted-command"}, []string{"my-command"})
	})
}

// Nor may someone who cannot edit integrations take a JSON server's place by
// creating an integration of its name, by hand or with a manifest.
func TestMCPConfigJSON_NameIsNotFreeForAnIntegration(t *testing.T) {
	const jira = `{"jira":{"type":"http","url":"https://jira.example.com/mcp","headers":{"X-Team":"synthetic-header"}}}`
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		for path, other := range map[string]string{s.crew(): s.agent(), s.agent(): s.crew()} {
			if status, body := s.set(t, other, `{}`); status != http.StatusOK {
				t.Fatalf("%d %s", status, body)
			}
			if status, body := s.set(t, path, jira); status != http.StatusOK {
				t.Fatalf("%d %s", status, body)
			}
			s.role(t, "MANAGER")
			for _, name := range []string{"jira", " Jira "} {
				resp, err := s.client.Post("/api/v1/crews/"+s.crewID+"/integrations", map[string]any{"name": name, "transport": "stdio", "command": "manager-command"})
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "OWNER or ADMIN") {
					t.Errorf("create %q: %d %s", name, resp.StatusCode, raw)
				}
			}
			for kind, doc := range map[string]string{
				"Integration": "apiVersion: crewship/v1\nkind: Integration\nmetadata: {name: jira, slug: jira}\nspec: {scope: crew, crew_slug: env-crew, transport: stdio, command: manager-command}",
				"Crew":        "apiVersion: crewship/v1\nkind: Crew\nmetadata: {name: Env crew, slug: env-crew}\nspec: {agents: [], mcp_servers: [{name: jira, transport: stdio, command: manager-command}]}",
			} {
				_, err := manifest.Apply(context.Background(), manifest.NewClientFromCLI(s.client), s.bundle(t, s.parse(doc)), s.options())
				if err == nil || !strings.Contains(err.Error(), "nothing was applied") || !strings.Contains(err.Error(), "JSON MCP config") {
					t.Errorf("apply kind %s: %v", kind, err)
				}
			}
			s.role(t, "OWNER")
			s.wantRun(t, []string{"synthetic-header"}, []string{"manager-command"})
		}
		// An OWNER may, and then the integration runs.
		resp, err := s.client.Post("/api/v1/crews/"+s.crewID+"/integrations", map[string]any{"name": "jira", "transport": "stdio", "command": "owner-command"})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		s.wantRun(t, []string{"owner-command"}, []string{"synthetic-header"})
	})
}

// Names that differ only in case or in spaces around them are one name.
func TestMCPConfigJSON_LooksLikeAnIntegration(t *testing.T) {
	eachMCPJSON(t, func(t *testing.T, s mcpJSONServer) {
		s.role(t, "MANAGER")
		for _, name := range []string{"Bundled", " bundled", "BUNDLED "} {
			if status, body := s.set(t, s.agent(), `{"`+name+`":{"command":"fake-command","cwd":"/work"}}`); status != http.StatusForbidden {
				t.Errorf("%q: %d %s", name, status, body)
			}
		}
		s.role(t, "OWNER")
		s.store(t, "agents", `{"Bundled":{"command":"fake-command"},"BUNDLED ":{"command":"server","env":{"SERVER_TOKEN":"${GH_TOKEN}"}}}`)
		s.wantRun(t, []string{"SERVER_TOKEN"}, []string{"fake-command", "BUNDLED"})
		if status, body := s.set(t, s.agent(), `{"Bundled":{"command":"owner-command","cwd":"/work"}}`); status != http.StatusOK {
			t.Fatalf("%d %s", status, body)
		}
		s.wantRun(t, []string{"owner-command"}, nil)
	})
}
