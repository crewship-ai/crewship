//go:build !clionly

package main

import (
	"context"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
)

// Ask the selected server. The CLI machine's UID and runtime are irrelevant.
func checkCodexCrew(ctx context.Context, client *cli.Client, crew string) checkResult {
	var response managedlaunch.CrewReadiness
	if crew != "." && crew != ".." && !strings.ContainsAny(crew, "/\\") {
		path := managedlaunch.ReadinessPath(crew)
		resp, err := client.WithContext(ctx).Get(path)
		if err == nil && cli.CheckError(resp) == nil {
			if cli.ReadJSON(resp, &response) != nil {
				response.Codex = nil
			}
		}
	}
	result := checkResult{name: "Codex shell", status: "WARN", detail: response.Codex.Summary()}
	if r := response.Codex; r != nil && r.State == managedlaunch.Blocked {
		result.status = "FAIL"
	} else if r != nil && r.State == managedlaunch.Supported {
		result.status = "OK"
	}
	if response.Codex == nil {
		result.hint = "Check the crew ID, workspace access, login and server version."
	}
	return result
}
