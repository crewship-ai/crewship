package internalapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
)

// CodexSelection checks transitions, including a move and enabling tools on
// an existing read-only agent. Updating an unchanged selection is a repair.
func CodexSelection(ctx context.Context, c Client, crew, adapter, profile string, alreadySelected bool) (string, error) {
	if !managedlaunch.WithTools(adapter, profile) {
		return "", nil
	}
	var response managedlaunch.CrewReadiness
	if crew != "" {
		res, err := c.Get(ctx, managedlaunch.ReadinessPath(crew))
		if err == nil && res != nil && res.StatusCode == 200 && res.Body != nil {
			if json.NewDecoder(io.LimitReader(res.Body, 10<<20)).Decode(&response) != nil {
				response.Codex = nil
			}
		}
	}
	if response.Codex != nil && response.Codex.State == managedlaunch.ShellVerified {
		// A crew-only response from an older server cannot verify this agent.
		response.Codex = nil
	}
	summary := response.Codex.Summary()
	if response.Codex != nil && response.Codex.State == managedlaunch.Blocked && !alreadySelected {
		return "", errors.New(summary)
	}
	return summary, nil
}
