package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestWorkspaceMemberCapsMachineConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		body string
	}{
		{"set", []string{"routine.run", "issue.create"}, `{"set":["routine.run","issue.create"]}`},
		{"set", []string{"chat"}, `{"set":["chat"]}`},
		{"grant", []string{"routine.run"}, `{"grant":["routine.run"]}`},
		{"revoke", []string{"issue.create"}, `{"revoke":["issue.create"]}`},
		{"preset", []string{"chat"}, `{"preset":"chat"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := clitest.NewStubServer()
			defer s.Close()
			caps := []string{"chat"}
			if tc.args[0] == "routine.run" {
				caps = append(caps, tc.args...)
			}
			want := map[string]any{"user_id": "u-1", "role": "MEMBER", "capabilities": caps}
			s.OnPatch(covCapsPath, clitest.JSONResponse(200, want))
			covSetupCli10(t, s.URL())
			flagFormat = "json"
			cmd, args, err := workspaceMemberCapabilitiesCmd.Find(append([]string{tc.name, "u-1"}, tc.args...))
			if err != nil || cmd.Name() != tc.name {
				t.Fatalf("find %s: %v", tc.name, err)
			}
			if err := cmd.ValidateArgs(args); err != nil {
				t.Fatal(err)
			}
			stdout, err := captureStdoutCovCli10(t, func() error { return cmd.RunE(cmd, args) })
			if err != nil {
				t.Fatal(err)
			}
			calls := s.CallsFor("PATCH", covCapsPath)
			if len(calls) != 1 || string(calls[0].Body) != tc.body {
				t.Fatalf("expected a single PATCH %s, got %+v", tc.body, calls)
			}
			var got struct {
				UserID       string   `json:"user_id"`
				Role         string   `json:"role"`
				Capabilities []string `json:"capabilities"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil || got.UserID != "u-1" || got.Role != "MEMBER" || !reflect.DeepEqual(got.Capabilities, caps) {
				t.Fatalf("expected server confirmation, got %q (%v)", stdout, err)
			}
		})
	}
}

func TestWorkspaceMemberCapsSetRejectsEmptyOrDenied(t *testing.T) {
	s := clitest.NewStubServer()
	defer s.Close()
	s.OnPatch(covCapsPath, clitest.JSONResponse(403, map[string]string{"error": "Forbidden"}))
	covSetupCli10(t, s.URL())
	flagFormat = "json"
	cmd, _, err := workspaceMemberCapabilitiesCmd.Find([]string{"set"})
	if err != nil || cmd.Name() != "set" {
		t.Fatalf("find set: %v", err)
	}
	if cmd.ValidateArgs([]string{"u-1"}) == nil {
		t.Fatal("missing capabilities must not reset a member")
	}
	stdout, err := captureStdoutCovCli10(t, func() error { return cmd.RunE(cmd, []string{"u-1", "chat"}) })
	if err == nil || stdout != "" {
		t.Fatalf("denied change reported success: %q, %v", stdout, err)
	}
}
