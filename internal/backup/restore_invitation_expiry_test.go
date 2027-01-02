package backup

import "testing"

func TestRestoreExpiresRevokedInvitations(t *testing.T) {
	const future = "2099-01-01T00:00:00Z"
	rows := []map[string]any{
		{"id": "pending", "token": "old", "expires_at": future},
		{"id": "closed", "token": "revoked:previous", "expires_at": future},
		{"id": "used", "accepted_at": "2026-01-01", "expires_at": future},
		{"id": "current", "token": "old", "expires_at": future},
	}
	dump := &DBDump{Tables: map[string][]map[string]any{"workspace_invitations": rows}}
	r := todaysRights{open: map[string]map[string]map[string]any{
		"workspace_invitations": {"current": {"token": "today", "expires_at": future}},
	}}
	for range 2 {
		r.closeOpenings(dump)
		for i, marker := range []string{"revoked:restore:pending", "revoked:previous"} {
			if rows[i]["token"] != marker || rows[i]["expires_at"] != "1970-01-01T00:00:00Z" {
				t.Errorf("invitation %d must be revoked and expired", i)
			}
		}
		if rows[2]["expires_at"] != future || rows[3]["expires_at"] != future || rows[3]["token"] != "today" {
			t.Error("restore changed accepted history or today's invitation terms")
		}
	}
}
