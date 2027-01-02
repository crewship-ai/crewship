package backup

import (
	"context"
	"database/sql"
	"testing"
)

// Fourth security review, #4: a routine http step approval names the
// credential it was approved for (credential_id, a bare TEXT reference with
// no foreign key). A fork must bind the approval to the fork's copy of that
// credential, not to the source's id.
func TestRemapIDs_RoutineHTTPApprovalFollowsTheForkedCredential(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/remap.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`
		CREATE TABLE workspaces (id TEXT PRIMARY KEY);
		CREATE TABLE credentials (id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL REFERENCES workspaces(id));
		CREATE TABLE routine_http_credential_approvals (pipeline_id TEXT NOT NULL, workspace_id TEXT NOT NULL,
			credential_id TEXT NOT NULL DEFAULT '', credential_type TEXT NOT NULL, url_template TEXT NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	dump := &DBDump{Tables: map[string][]map[string]any{
		"workspaces":  {{"id": "ws_src"}},
		"credentials": {{"id": "cred_src", "workspace_id": "ws_src"}},
		"routine_http_credential_approvals": {
			{"pipeline_id": "p1", "workspace_id": "ws_src", "credential_id": "cred_src", "credential_type": "api_key", "url_template": "https://a.example/"},
			{"pipeline_id": "p1", "workspace_id": "ws_src", "credential_id": "cred_not_in_bundle", "credential_type": "api_key", "url_template": "https://b.example/"},
		},
	}}
	if err := RemapIDs(context.Background(), db, dump); err != nil {
		t.Fatalf("RemapIDs: %v", err)
	}
	newCred := dump.Tables["credentials"][0]["id"]
	if newCred == "cred_src" {
		t.Fatalf("credential id was not regenerated")
	}
	rows := dump.Tables["routine_http_credential_approvals"]
	if rows[0]["credential_id"] != newCred {
		t.Fatalf("approval credential_id = %v, want the forked credential %v", rows[0]["credential_id"], newCred)
	}
	if rows[1]["credential_id"] != "cred_not_in_bundle" {
		t.Fatalf("approval of a credential the bundle lacks = %v, want it left alone (it approves nothing)", rows[1]["credential_id"])
	}
}
