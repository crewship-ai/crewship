package api

import (
	"database/sql"
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// failScanOn makes every read of table fail with a driver error when it
// reaches a row matching cond, after earlier rows were returned. The table is
// renamed and replaced by a view whose filter raises "malformed JSON" on that
// row; the value depends on the row, so SQLite cannot evaluate it up front.
// database/sql closes the rows itself on such an error and only rows.Err()
// reports it, so a caller that checks rows.Close() alone sees a short, clean
// result.
func failScanOn(t *testing.T, db *sql.DB, table, cond string) {
	t.Helper()
	execOrFatal(t, db, `ALTER TABLE `+table+` RENAME TO `+table+`__scanfail`)
	execOrFatal(t, db, `CREATE VIEW `+table+` AS SELECT * FROM `+table+`__scanfail
		WHERE json_extract(CASE WHEN `+cond+` THEN 'not json' ELSE '1' END, '$') IS NOT NULL`)
}

// An agent opted out of a server open to every agent. When the bindings scan
// fails partway, the gateway must fail the request, not hand out the server
// whose opt-out row it never read.
func TestMCPGatewayServers_BindingsScanErrorFailsClosed(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-a", "streamable-http", "https://a.example.com", "all")
	f.server(t, "srv-optout", "streamable-http", "https://optout.example.com", "all")
	f.bind(t, f.agent, "srv-a", "", 1, "", "")
	f.bind(t, f.agent, "srv-optout", "", 0, "", "")
	failScanOn(t, f.db, "agent_mcp_bindings", "mcp_server_id = 'srv-optout'")

	code, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if code == http.StatusOK {
		t.Fatalf("partial bindings answered 200 with servers %+v", resp.Servers)
	}
}

// A partial member scan undercounts readers outside the chat and confirms an
// audience it never checked.
func TestChatArtifactsAudience_MemberScanErrorIsAnError(t *testing.T) {
	db := testutil.MigratedDB(t).DB
	execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES ('aa-u1','u1@x','One'),('aa-u4','u4@x','Four')`)
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('aa-ws','W','aa-w')`)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('aa-m1','aa-ws','aa-u1','OWNER'),('aa-m4','aa-ws','aa-u4','ADMIN')`)
	execOrFatal(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('aa-crew','aa-ws','Research','research')`)
	execOrFatal(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('aa-agent','aa-ws','aa-crew','Scout','scout')`)
	// A group chat with no creator: aa-u1 reads it as a participant, while the
	// admin aa-u4 outside the crew cannot read it but can open the agent's files.
	execOrFatal(t, db, `INSERT INTO chats (id, workspace_id, agent_id, created_by, visibility) VALUES ('aa-chat','aa-ws','aa-agent',NULL,'group')`)
	execOrFatal(t, db, `INSERT INTO chat_participants (chat_id, user_id) VALUES ('aa-chat','aa-u1')`)
	h := NewChatArtifactsAudienceHandler(db, newTestLogger())
	if _, out := artifactsAudienceFor(t, h, "aa-u1", ""); out.AudienceConfirmed {
		t.Fatalf("an admin outside the chat must block confirmation: %+v", out)
	}
	failScanOn(t, db, "workspace_members", "user_id = 'aa-u4'")

	code, out := artifactsAudienceFor(t, h, "aa-u1", "")
	if code == http.StatusOK {
		t.Fatalf("partial member scan answered 200: %+v", out)
	}
}
