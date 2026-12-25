package main

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestMemberRoleConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name             string
		workspace, clear bool
		code             int
		result           map[string]string
		wantError        bool
	}{
		{"workspace", true, false, 200, map[string]string{"status": "updated", "role": "MANAGER", "member_id": "m1"}, false},
		{"crew", false, false, 200, map[string]string{"status": "updated", "role": "MANAGER"}, false},
		{"clear", false, true, 200, map[string]string{"status": "updated", "role": ""}, false},
		{"clear missing role", false, true, 200, map[string]string{"status": "updated"}, true},
		{"wrong member", true, false, 200, map[string]string{"status": "updated", "role": "MANAGER", "member_id": "m2"}, true},
		{"denied", false, false, 403, map[string]string{"error": "Forbidden"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := clitest.NewStubServer()
			defer s.Close()
			covSetupCli10(t, s.URL())
			flagFormat = "json"
			path := "/api/v1/crews/c1/members/m1"
			cmd := crewMemberSetRoleCmd
			args := []string{"core", "m1", "manager"}
			if tc.workspace {
				base := "/api/v1/workspaces/" + covWorkspaceIDCli10 + "/members"
				s.OnGet(base, clitest.JSONResponse(200, []map[string]string{{"id": "m1", "user_id": "u1"}}))
				path = base + "/m1"
				cmd = workspaceMemberRoleCmd
				args = []string{"u1", "manager"}
			} else {
				s.OnGet("/api/v1/crews", clitest.JSONResponse(200, []map[string]string{{"slug": "core", "id": "c1"}}))
				if tc.clear {
					setFlagCovCli10(t, cmd, "clear", "true")
					args = args[:2]
				}
			}
			s.OnPatch(path, clitest.JSONResponse(tc.code, tc.result))
			stdout, err := captureStdoutCovCli10(t, func() error { return cmd.RunE(cmd, args) })
			if calls := s.CallsFor("PATCH", path); len(calls) != 1 {
				t.Fatalf("PATCH count: %d", len(calls))
			}
			if tc.wantError {
				if err == nil || stdout != "" {
					t.Fatalf("unexpected confirmation %q, err=%v", stdout, err)
				}
				return
			}
			var got map[string]string
			if err != nil || json.Unmarshal([]byte(stdout), &got) != nil {
				t.Fatalf("confirmation: %q, err=%v", stdout, err)
			}
			role, ok := got["role"]
			if !ok || role != tc.result["role"] || got["status"] != "updated" || got["member_id"] != "m1" {
				t.Fatalf("wrong confirmation: %v", got)
			}
		})
	}
}
