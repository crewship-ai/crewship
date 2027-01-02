package backup

import (
	"reflect"
	"testing"
)

// A tool stays connected to its agent when its credential is deleted here. Only
// the credential and its approval are gone, and other tools keep theirs.
func TestToolOfADeletedCredentialStaysConnected(t *testing.T) {
	db := openMigratedDBCov(t)
	ws, _ := seedCovWorkspace(t, db, "tool")
	for _, q := range []string{
		`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('live',?,'LIVE','fixture','u_cov_tool')`,
		`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('dead',?,'DEAD','fixture','u_cov_tool')`,
		`UPDATE credentials SET deleted_at='2026-03-02T00:00:00Z' WHERE id='dead' AND workspace_id=?`,
	} {
		if _, err := db.Exec(q, ws); err != nil {
			t.Fatal(err)
		}
	}
	tool := func(id string, credential, approved any) map[string]any {
		return map[string]any{"id": id, "agent_id": "a_cov_tool", "mcp_server_id": "server-" + id, "mcp_server_scope": "workspace", "enabled": int64(1),
			"credential_id": credential, "credential_approved_by": approved}
	}
	bundle := []map[string]any{tool("one", "dead", "u_cov_tool"), tool("two", "live", "u_cov_tool"), tool("three", nil, nil)}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	got, out, err := withoutDeletedCredentials(t.Context(), tx, "agent_mcp_bindings", bundle, primaryKeys{})
	if err != nil || out != 0 {
		t.Fatalf("%d left out, %v", out, err)
	}
	if want := []map[string]any{tool("one", nil, nil), tool("two", "live", "u_cov_tool"), tool("three", nil, nil)}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	if bundle[0]["credential_id"] != "dead" {
		t.Error("the rows of the backup were changed")
	}
}
