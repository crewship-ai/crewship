package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An agent's config is given out only when its MCP servers and its own choices
// about them were read in full. Otherwise a server that was switched off for
// the agent, or replaced by its crew, would be in the config.
func TestAgentConfigNeedsReadableMCPServers(t *testing.T) {
	servers := "id,name,display_name,transport,endpoint,command,args_json,env_json,icon,default_access,enabled,deleted_at,"
	for _, table := range []struct{ name, columns, column string }{
		{"workspace_mcp_servers", servers + "workspace_id", "transport"},
		{"crew_mcp_servers", servers + "crew_id", "transport"},
		{"agent_mcp_bindings", "agent_id,mcp_server_id,credential_id,enabled,cred_type,cred_header,env_var_name,credential_approved_by", "mcp_server_id"},
	} {
		// What the column reads as in the first and in the second row.
		for _, tc := range []struct {
			name, value string
			status      int
		}{
			{"readable", table.column, http.StatusOK},
			{"query fails", "", http.StatusInternalServerError},
			{"row cannot be scanned", "NULL", http.StatusInternalServerError},
			{"reading stops half way", "CASE WHEN rowid = (SELECT MIN(rowid) FROM stored) THEN " + table.column + " ELSE json(" + table.column + " || '{') END", http.StatusInternalServerError},
		} {
			t.Run(table.name+"/"+tc.name, func(t *testing.T) {
				setTestEncryptionKey(t)
				db := setupTestDB(t)
				h := covCfgHandler(db)
				wsID := seedTestWorkspace(t, db, seedTestUser(t, db))
				crewID := seedCrewRow(t, db, "crRead", wsID, "Read", "read")
				agentID := seedAgentRow(t, db, "agRead", wsID, crewID, "Read", "reader", "AGENT")
				for _, id := range []string{"one", "two"} {
					covCfgSeedWSServer(t, db, "ws-"+id, wsID, "shared-"+id, "streamable-http", "https://"+id+".example.com", "", "", "")
					covCfgSeedCrewServer(t, db, "cs-"+id, crewID, "crew-"+id, "streamable-http", "https://crew-"+id+".example.com")
					mustExec(t, db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, enabled) VALUES (?, ?, ?, 'workspace', 0)`, "b-"+id, agentID, "ws-"+id)
				}
				mustExec(t, db, `ALTER TABLE `+table.name+` RENAME TO stored`)
				if tc.value != "" {
					columns := strings.Replace(","+table.columns+",", ","+table.column+",", ","+tc.value+" AS "+table.column+",", 1)
					mustExec(t, db, `CREATE VIEW `+table.name+` AS SELECT `+strings.Trim(columns, ",")+` FROM stored`)
				}

				w := httptest.NewRecorder()
				h.resolveAgentConfig(w, httptest.NewRequest("GET", "/", nil), agentID)
				if w.Code != tc.status {
					t.Errorf("status = %d, want %d", w.Code, tc.status)
				}
				body := w.Body.String()
				if got, want := strings.Contains(body, "crew-one"), tc.status == http.StatusOK; got != want {
					t.Errorf("crew server in the answer = %v, want %v", got, want)
				}
				if strings.Contains(body, "shared-") {
					t.Error("the answer has a server that is switched off for the agent")
				}
			})
		}
	}
}

// The default connector switches the other servers off. When its settings
// cannot be read, nobody knows whether it does, so the config is not given out.
func TestAgentConfigNeedsReadableDefaultConnector(t *testing.T) {
	for _, tc := range []struct {
		name            string
		on, set, broken bool
		status          int
		wantServer      bool
	}{
		{name: "off", set: true, status: http.StatusOK, wantServer: true},
		{name: "off and unreadable", set: true, broken: true, status: http.StatusOK, wantServer: true},
		{name: "on without settings", on: true, status: http.StatusOK, wantServer: true},
		{name: "on", on: true, set: true, status: http.StatusOK},
		{name: "on and unreadable", on: true, set: true, broken: true, status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestEncryptionKey(t)
			db := setupTestDB(t)
			h := covCfgHandler(db)
			var log bytes.Buffer
			h.logger = slog.New(slog.NewTextHandler(&log, nil))
			h.composioDefaultConnector.Store(tc.on)
			wsID := seedTestWorkspace(t, db, seedTestUser(t, db))
			agentID := seedAgentRow(t, db, "agDef", wsID, "", "Def", "def", "AGENT")
			covCfgSeedWSServer(t, db, "ws-older", wsID, "older-server", "streamable-http", "https://older.example.com", "", "", "")
			if tc.set {
				dcSeedDefaults(t, db, wsID, "user-x", "mcp_x")
			}
			if tc.broken {
				mustExec(t, db, `ALTER TABLE composio_settings RENAME TO stored`)
			}

			w := httptest.NewRecorder()
			h.resolveAgentConfig(w, httptest.NewRequest("GET", "/", nil), agentID)
			if w.Code != tc.status {
				t.Errorf("status = %d, want %d", w.Code, tc.status)
			}
			if tc.status != http.StatusOK && !strings.Contains(log.String(), "agent_id="+agentID) {
				t.Errorf("the log does not name the agent: %s", log.String())
			}
			if got := strings.Contains(w.Body.String(), "older-server"); got != tc.wantServer {
				t.Errorf("older server in the answer = %v, want %v", got, tc.wantServer)
			}
		})
	}
}
