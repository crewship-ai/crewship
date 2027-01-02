package main

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

// datasetWaitAgentIdle waits until the agent has no pending, queued or
// running run, so a seeded prompt is not saved without running because the
// agent is still busy (an issue execution the board phase started, slower
// while devcontainer images are rebuilt). The caller's context bounds it.
func datasetWaitAgentIdle(ctx context.Context, client *cli.Client, agentID string, interval time.Duration) error {
	for {
		busy, err := datasetAgentBusy(client.WithContext(ctx), agentID)
		if err != nil {
			return err
		}
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("agent stayed busy with another run")
		case <-time.After(interval):
		}
	}
}

func datasetAgentBusy(client *cli.Client, agentID string) (bool, error) {
	var runs []struct {
		Status string `json:"status" yaml:"status"`
	}
	resp, err := client.Get("/api/v1/agents/" + url.PathEscape(agentID) + "/runs?limit=20")
	if err != nil || cli.CheckError(resp) != nil || cli.ReadJSON(resp, &runs) != nil {
		return false, errors.New("cannot read the agent's runs")
	}
	for _, r := range runs {
		switch r.Status {
		case "PENDING", "QUEUED", "RUNNING":
			return true, nil
		}
	}
	return false, nil
}
