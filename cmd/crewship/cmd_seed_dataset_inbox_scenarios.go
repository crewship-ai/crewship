package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

type datasetInboxSources struct {
	ConversationID, RecipientID                           string
	DocumentPageID, DocumentChatID, SubmissionID, AgentID string
}

func seedDatasetInboxScenarios(ctx context.Context, workspaceClient, instanceClient *cli.Client, out io.Writer, evidence ...datasetInboxSources) ([]datasetStepResult, error) {
	workspaceClient = workspaceClient.WithContext(ctx)
	if instanceClient != nil {
		instanceClient = instanceClient.WithContext(ctx)
	}
	keys := []string{"run_needs_input", "destructive_op", "cost_threshold", "target_environment", "custom", "custom_history", "keeper_access_request", "memory_proposal", "issue_task_review", "missed_schedule", "paused_schedule", "digest", "automation_enqueue_failed", "backup_incident", "provider_login", "system_notice"}
	var results []datasetStepResult

	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		client := workspaceClient
		switch key {
		case "provider_login", "backup_incident", "system_notice":
			client = instanceClient
		}
		if client == nil || client.GetWorkspaceID() != workspaceClient.GetWorkspaceID() {
			results = append(results, datasetStepResult{Step: key, Status: "MISSING", Detail: "Instance administrator client for the demo workspace is required"})
			continue
		}
		result := seedDatasetInboxScenario(ctx, client, key)
		results = append(results, result)
	}
	var sources datasetInboxSources
	if len(evidence) == 1 {
		sources = evidence[0]
	}
	results = append(results, seedDatasetInboxProjections(workspaceClient, sources)...)
	for _, key := range []string{"dm", "email", "security_notice", "ownership_transfer"} {
		results = append(results, datasetStepResult{Step: key, Status: "PLANNED"})
	}
	incomplete := 0
	for _, row := range results {
		if row.Status == "FAILED" || row.Status == "MISSING" {
			incomplete++
		}
		label := row.Step
		if row.Status == "PREREQ" {
			label += " " + row.Detail
		}
		if row.ID != "" {
			label += " " + row.ID
		}
		if _, err := fmt.Fprintf(out, "%s %s\n", row.Status, label); err != nil {
			return results, err
		}
	}
	if incomplete > 0 {
		return results, fmt.Errorf("%d required demo inbox scenarios incomplete", incomplete)
	}
	return results, nil
}

var demoInboxResourceID = regexp.MustCompile(`^[A-Za-z0-9_:.\-]{1,256}$`)

func seedDatasetInboxScenario(ctx context.Context, client *cli.Client, key string) datasetStepResult {
	result := datasetStepResult{Step: key, Status: "FAILED"}
	waitCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	client = client.WithContext(waitCtx)
	requestKey, version := key, 1
	if key == "custom_history" {
		requestKey, version = "custom", 2
	}
	started := false
	var resp *http.Response
	var err error
	for {
		resp, err = client.Post("/api/v1/demo/scenarios", map[string]any{"key": requestKey, "version": version})
		if err != nil || resp.StatusCode != http.StatusAccepted {
			break
		}
		var pending struct {
			Key, Status string
			Started     bool
		}
		if err := cli.ReadJSON(resp, &pending); err != nil || pending.Key != requestKey || pending.Status != "PENDING" {
			result.Detail = "Invalid pending receipt"
			return result
		}
		started = started || pending.Started
		select {
		case <-waitCtx.Done():
			result.Detail = "Original scenario still pending"
			return result
		case <-time.After(5 * time.Second):
		}
	}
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
	if err := cli.ReadJSON(resp, &body); err != nil || body.Key != requestKey {
		result.Detail = "Invalid scenario response"
		return result
	}
	switch body.Status {
	case "EXISTING", "CREATED":
		if !demoInboxResourceID.MatchString(body.ID) {
			result.Detail = "Scenario returned an invalid resource ID"
			return result
		}
		result.ID = body.ID
	case "MISSING", "FAILED":
	default:
		result.Detail = "Unknown scenario status"
		return result
	}
	result.Status = body.Status
	if result.Status == "EXISTING" && started {
		result.Status = "CREATED"
	}
	if key == "custom_history" && result.ID != "" {
		if err := confirmDemoApprovalHistory(client, result.ID); err != nil {
			result.Status = "FAILED"
			result.Detail = "Could not verify the historical approval decision"
		}
	}
	return result
}

// The historical specimen is a separate version of the custom gate. Decide it
// through the same endpoint as the inbox, preserving any previous human choice.
func confirmDemoApprovalHistory(client *cli.Client, id string) error {
	path := "/api/v1/approvals/" + id
	read := func() (string, error) {
		resp, err := client.Get(path)
		if err != nil {
			return "", err
		}
		if err := cli.CheckError(resp); err != nil {
			return "", err
		}
		var row struct{ ID, Status, Kind string }
		if err := cli.ReadJSON(resp, &row); err != nil {
			return "", err
		}
		if row.ID != id || row.Kind != "custom" {
			return "", fmt.Errorf("unexpected approval source")
		}
		return row.Status, nil
	}
	state, err := read()
	if err != nil {
		return err
	}
	if state == "pending" {
		resp, err := client.Post(path+"/decide", map[string]string{"status": "denied"})
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusConflict {
			if err := cli.CheckError(resp); err != nil {
				return err
			}
		}
		resp.Body.Close()
		state, err = read()
		if err != nil {
			return err
		}
	}
	if state != "approved" && state != "denied" {
		return fmt.Errorf("approval decision unavailable")
	}
	return nil
}

// Only report personal projections whose source still opens for this caller.
func seedDatasetInboxProjections(client *cli.Client, sources datasetInboxSources) []datasetStepResult {
	rows := []datasetStepResult{{Step: "mention", Status: "MISSING"}, {Step: "agent_request_result", Status: "MISSING"}}
	status, err := client.Get("/api/v1/documents/status")
	var service struct {
		Enabled *bool `json:"enabled" yaml:"enabled"`
	}
	if err == nil {
		err = cli.CheckError(status)
	}
	if err == nil {
		err = cli.ReadJSON(status, &service)
	}
	docsEnabled := err == nil && service.Enabled != nil && *service.Enabled
	if !docsEnabled {
		if err != nil || service.Enabled == nil {
			rows[1].Status, rows[1].Detail = "FAILED", "Could not confirm Documents availability"
		} else {
			rows[1].Status, rows[1].Detail = "PREREQ", "documents service not configured on this installation"
		}
	}
	documentMatches := false
	if docsEnabled {
		documentMatches, err = confirmInboxDocument(client, sources)
		if err != nil {
			rows[1].Status, rows[1].Detail = "FAILED", "Could not verify the source document request"
		}
	}
	cursor := ""
	seen := map[string]bool{}
	for {
		resp, err := client.Get("/api/v1/inbox?kind=message&state=all&limit=100&cursor=" + url.QueryEscape(cursor))
		var page struct {
			Rows []struct {
				ID        string
				Kind      string
				Workspace string `json:"workspace_id" yaml:"workspace_id"`
				Recipient string `json:"target_user_id" yaml:"target_user_id"`
				Role      string `json:"target_role" yaml:"target_role"`
				Source    string `json:"source_id" yaml:"source_id"`
				Payload   struct {
					Subkind      string
					Conversation string `json:"conversation_id" yaml:"conversation_id"`
					Page         string `json:"page_id" yaml:"page_id"`
				}
			}
			More bool   `json:"has_more" yaml:"has_more"`
			Next string `json:"next_cursor" yaml:"next_cursor"`
		}
		if err == nil {
			err = cli.CheckError(resp)
		}
		if err == nil {
			err = cli.ReadJSON(resp, &page)
		}
		if err != nil {
			break
		}
		for _, item := range page.Rows {
			if item.Workspace != client.GetWorkspaceID() || item.Kind != "message" || item.Role != "" || item.Recipient == "" || item.Recipient != sources.RecipientID || !demoInboxResourceID.MatchString(item.ID) {
				continue
			}
			var index int
			var source, path string
			switch item.Payload.Subkind {
			case "mention":
				source = item.Payload.Conversation
				if source != sources.ConversationID || item.Source != "mention_"+source+"_"+item.Recipient {
					continue
				}
				path = "/api/v1/conversations/" + source
			case "agent_request_result":
				if !documentMatches {
					continue
				}
				index = 1
				source = item.Payload.Page
				if source != sources.DocumentPageID || item.Source != "document-result:"+source {
					continue
				}
				path = "/api/v1/pages/" + url.PathEscape("@"+source)
			default:
				continue
			}
			if rows[index].Status == "EXISTING" || !demoInboxSourceID.MatchString(source) {
				continue
			}
			target, err := client.Get(path)
			if err != nil {
				rows[index].Status = "FAILED"
				continue
			}
			if err := cli.CheckError(target); err != nil {
				if target.StatusCode != http.StatusNotFound {
					rows[index].Status = "FAILED"
				}
				continue
			}
			var resource struct {
				ID          string
				HasDocument bool `json:"has_document" yaml:"has_document"`
			}
			if err := cli.ReadJSON(target, &resource); err == nil && resource.ID == source && (index == 0 || resource.HasDocument) {
				rows[index].Status, rows[index].ID = "EXISTING", item.ID
			}
		}
		if !page.More || rows[0].ID != "" && (!docsEnabled || rows[1].ID != "") {
			return rows
		}
		if page.Next == "" || seen[page.Next] {
			break
		}
		cursor = page.Next
		seen[cursor] = true
	}
	for i := range rows {
		if rows[i].Status == "MISSING" {
			rows[i].Status = "FAILED"
			rows[i].Detail = "Could not verify personal inbox projections"
		}
	}
	return rows
}

func confirmInboxDocument(client *cli.Client, s datasetInboxSources) (bool, error) {
	if !demoInboxSourceID.MatchString(s.DocumentChatID) || !demoInboxSourceID.MatchString(s.DocumentPageID) || s.SubmissionID == "" || s.AgentID == "" || s.RecipientID == "" {
		return false, nil
	}
	var page struct {
		Results []struct {
			Page       string `json:"page_id" yaml:"page_id"`
			Submission string `json:"submission_id" yaml:"submission_id"`
			Owner      string `json:"on_behalf_of_user_id" yaml:"on_behalf_of_user_id"`
			Agent      string `json:"agent_id" yaml:"agent_id"`
			Run        string `json:"run_id" yaml:"run_id"`
			Revision   *int
			Type       string
		}
	}
	if err := verifyBusinessGet(client, "/api/v1/chats/"+s.DocumentChatID+"/document-results", &page); err != nil {
		return false, err
	}
	for _, r := range page.Results {
		if r.Type == "document" && r.Submission == s.SubmissionID && r.Page == s.DocumentPageID && r.Owner == s.RecipientID && r.Agent == s.AgentID && r.Run != "" && r.Revision != nil && *r.Revision == 0 {
			return true, nil
		}
	}
	return false, nil
}

var demoInboxSourceID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
