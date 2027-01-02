package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestComposioBind_EmptyToolkitsIsAnError(t *testing.T) {
	const agentID = "c1111111111111111111111"
	for _, tc := range []struct {
		name, toolkits string
		given, refused bool
	}{
		{"empty", "", true, true},
		{"only commas", " , ", true, true},
		{"left out", "", false, false},
		{"one app", "gmail", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := covSetupCli5(t)
			path := "/api/v1/integrations/composio/agents/" + agentID + "/bind"
			stub.OnPost(path, clitest.JSONResponse(200, map[string]any{"agent_id": agentID, "user_id": "u1", "apps": []any{}}))
			cmd := &cobra.Command{}
			cmd.Flags().String("user", "u1", "")
			cmd.Flags().StringArray("app", nil, "")
			cmd.Flags().String("toolkits", "", "")
			if tc.given {
				if err := cmd.Flags().Set("toolkits", tc.toolkits); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			covCaptureStdoutCli5(t, func() { err = composioBindCmd.RunE(cmd, []string{agentID}) })
			if refused := err != nil && strings.Contains(err.Error(), "--toolkits"); refused != tc.refused {
				t.Errorf("err = %v, want refused=%v", err, tc.refused)
			}
			if sent := len(stub.CallsFor("POST", path)) > 0; sent == tc.refused {
				t.Errorf("request sent = %v", sent)
			}
		})
	}
	if !strings.Contains(composioBindCmd.Long, "EVERY connected app") {
		t.Error("the help does not say what binding without a selection does")
	}
}
