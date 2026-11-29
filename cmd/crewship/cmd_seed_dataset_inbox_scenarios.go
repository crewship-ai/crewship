package main

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/crewship-ai/crewship/internal/cli"
)

func seedDatasetInboxScenarios(ctx context.Context, client *cli.Client, out io.Writer) ([]datasetStepResult, error) {
	client = client.WithContext(ctx)
	keys := []string{"run_needs_input", "destructive_op", "cost_threshold", "target_environment", "custom", "keeper_access_request", "memory_proposal", "issue_task_review", "missed_schedule", "paused_schedule", "digest", "automation_enqueue_failed", "backup_incident", "provider_login", "system_notice"}
	var results []datasetStepResult
	var failed int
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		result := seedDatasetInboxScenario(client, key)
		results = append(results, result)
		if result.Status == "FAILED" {
			failed++
		}
	}
	for _, key := range []string{"mention", "agent_request_result"} {
		results = append(results, datasetStepResult{Step: key, Status: "MISSING", Detail: "Inbox projection has not been verified"})
	}
	for _, key := range []string{"dm", "email", "security_notice", "ownership_transfer"} {
		results = append(results, datasetStepResult{Step: key, Status: "PLANNED"})
	}
	for _, row := range results {
		if _, err := fmt.Fprintf(out, "%s %s\n", row.Status, row.Step); err != nil {
			return results, err
		}
	}
	if failed > 0 {
		return results, fmt.Errorf("%d demo inbox scenarios failed", failed)
	}
	return results, nil
}

func seedDatasetInboxScenario(client *cli.Client, key string) datasetStepResult {
	result := datasetStepResult{Step: key, Status: "FAILED"}
	resp, err := client.Post("/api/v1/demo/scenarios", map[string]any{"key": key, "version": 1})
	if err != nil {
		result.Detail = "Request failed"
		return result
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			result.Status = "MISSING"
		}
		result.Detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return result
	}
	var body struct{ Key, Status, ID string }
	if err := cli.ReadJSON(resp, &body); err != nil || body.Key != key {
		result.Detail = "Invalid scenario response"
		return result
	}
	switch body.Status {
	case "EXISTING", "CREATED":
		if body.ID == "" {
			result.Detail = "Scenario returned no resource ID"
			return result
		}
		result.ID = body.ID
	case "MISSING", "FAILED":
	default:
		result.Detail = "Unknown scenario status"
		return result
	}
	result.Status = body.Status
	return result
}
