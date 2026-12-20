package main

import (
	"context"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
)

// Ask the selected server. The CLI machine's UID and runtime are irrelevant.
func checkCodexCrew(ctx context.Context, client *cli.Client, crew, agent string) checkResult {
	var response managedlaunch.CrewReadiness
	if crew != "." && crew != ".." && !strings.ContainsAny(crew, "/\\") {
		path := managedlaunch.ReadinessPath(crew)
		if agent != "" {
			path += "&codex_agent=" + url.QueryEscape(agent)
		}
		resp, err := client.WithContext(ctx).Get(path)
		if err == nil && cli.CheckError(resp) == nil {
			if cli.ReadJSON(resp, &response) != nil {
				response.Codex = nil
			}
		}
	}
	if r := response.Codex; r != nil && (r.AgentID != agent || agent == "" && r.State == managedlaunch.ShellVerified) {
		response.Codex = nil
	}
	result := checkResult{name: "Codex shell", status: "WARN", detail: response.Codex.Summary()}
	if r := response.Codex; r != nil {
		switch r.State {
		case managedlaunch.ShellVerified:
			result.status = "PASS"
		case managedlaunch.Blocked:
			result.status = "FAIL"
		}
	} else {
		result.hint = "Check the crew ID, workspace access, login and server version."
	}
	if agent == "" && result.status == "WARN" {
		result.hint = "Use --codex-agent ID to check a specific tool-enabled agent."
	}
	return result
}
