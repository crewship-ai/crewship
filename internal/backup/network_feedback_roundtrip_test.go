package backup

import "testing"

func TestWorkspaceBackupRestoresFormerNetworkFeedbackAuthor(t *testing.T) {
	source := openMigratedDBCov(t)
	for _, suffix := range []string{"target", "other"} {
		workspace, crew := seedCovWorkspace(t, source, suffix)
		exec := func(statement string, args ...any) {
			t.Helper()
			if _, err := source.ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec("INSERT INTO users (id,email) VALUES (?,?)", "former-"+suffix, "former-"+suffix+"@example.org")
		exec("INSERT INTO chats (id,workspace_id,agent_id) VALUES (?,?,?)", "chat-"+suffix, workspace, "a_cov_"+suffix)
		exec("INSERT INTO crew_network_requests (id,crew_id,host,port,created_at,last_requested_at) VALUES (?,?,'example.org',443,'now','now')", "request-"+suffix, crew)
		exec("INSERT INTO crew_network_request_feedback (request_id,chat_id,user_id,reason,updated_at) VALUES (?,?,?,'docs','now')", "request-"+suffix, "chat-"+suffix, "former-"+suffix)
	}

	dump, err := DumpWorkspace(t.Context(), source, "ws_cov_target")
	if err != nil {
		t.Fatal(err)
	}
	target := openMigratedDBCov(t)
	if err := RestoreDump(t.Context(), target, dump); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := target.QueryRow("SELECT reason FROM crew_network_request_feedback WHERE request_id='request-target' AND user_id='former-target'").Scan(&reason); err != nil || reason != "docs" {
		t.Fatalf("restored feedback reason = %q, err = %v", reason, err)
	}
	var foreignUsers int
	if err := target.QueryRow("SELECT COUNT(*) FROM users WHERE id='former-other'").Scan(&foreignUsers); err != nil || foreignUsers != 0 {
		t.Fatalf("restored authors from other workspace = %d, err = %v", foreignUsers, err)
	}
}
