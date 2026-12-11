package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/cli"
)

// The mailbox demo: the server scenario "chat_mailbox" fills the durable chat
// queue of the demo agent (several chats of different demo people, messages
// waiting for the agent and for a model credential, and a group chat with
// queued messages from two members), and the agent's AGENT.md gets a short
// revision history through the person-facing memory entry route. Both are
// idempotent: the scenario keys every queued row by a client message id and
// each memory entry carries a fixed operation id.

const datasetMailboxAgentSlug = "alex"

// datasetMailboxMemoryEntries become three revisions of the agent's AGENT.md.
var datasetMailboxMemoryEntries = []string{
	"Birchwood Timber raised oak board prices by 6% in December.",
	"Paul reviews price changes before Peter updates the shop.",
	"Anna checks product photos on mobile before they go live.",
}

const datasetMailboxMinRevisions = 3

func seedDatasetMailbox(ctx context.Context, client *cli.Client) ([]datasetStepResult, error) {
	client = client.WithContext(ctx)
	chats := seedDatasetInboxScenario(ctx, client, "chat_mailbox")
	chats.Step = "mailbox.chats"
	if chats.Status == "MISSING" && chats.Detail == "HTTP 404" {
		chats.Status, chats.Detail = "PREREQ", "demo scenarios not enabled on this server (CREWSHIP_DEMO_SCENARIOS)"
	} else if chats.Status == "MISSING" && chats.Detail == "" {
		chats.Detail = "demo agent " + datasetMailboxAgentSlug + " or the team-chat demo people are missing"
	}
	memory := seedDatasetMailboxMemory(client)
	rows := []datasetStepResult{chats, memory}
	var failed []string
	for _, r := range rows {
		if r.Status == "FAILED" || r.Status == "MISSING" {
			failed = append(failed, r.Step)
		}
	}
	if len(failed) > 0 {
		return rows, fmt.Errorf("mailbox demo incomplete: %v", failed)
	}
	return rows, nil
}

func seedDatasetMailboxMemory(client *cli.Client) datasetStepResult {
	row := datasetStepResult{Step: "mailbox.memory-history", Status: "FAILED"}
	resp, err := client.Get("/api/v1/agents")
	if err != nil {
		row.Detail = "list agents failed"
		return row
	}
	if err := cli.CheckError(resp); err != nil {
		row.Detail = "list agents: " + err.Error()
		return row
	}
	var agents []struct {
		ID   string `json:"id" yaml:"id"`
		Slug string `json:"slug" yaml:"slug"`
	}
	if err := cli.ReadJSON(resp, &agents); err != nil {
		row.Detail = "parse agents failed"
		return row
	}
	agentID := ""
	for _, a := range agents {
		if a.Slug == datasetMailboxAgentSlug {
			agentID = a.ID
		}
	}
	if agentID == "" {
		row.Status, row.Detail = "MISSING", "demo agent "+datasetMailboxAgentSlug+" not found"
		return row
	}
	created := false
	for i, text := range datasetMailboxMemoryEntries {
		resp, err := client.Post("/api/v1/agents/"+url.PathEscape(agentID)+"/memory/entries", map[string]any{
			"operation_id": fmt.Sprintf("demo-mailbox-memory-v1-%d", i+1),
			"text":         text,
		})
		if err != nil {
			row.Detail = "memory entry request failed"
			return row
		}
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			err := cli.CheckError(resp)
			row.Detail = fmt.Sprintf("memory entry %d: HTTP %d", i+1, resp.StatusCode)
			if err != nil {
				row.Detail += ": " + err.Error()
			}
			return row
		}
		var out struct {
			Revision   int64 `json:"revision" yaml:"revision"`
			Idempotent bool  `json:"idempotent" yaml:"idempotent"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil || out.Revision <= 0 {
			row.Detail = "invalid memory entry response"
			return row
		}
		created = created || !out.Idempotent
	}
	count, err := datasetMailboxRevisions(client)
	if err != nil {
		row.Detail = err.Error()
		return row
	}
	if count < datasetMailboxMinRevisions {
		row.Status, row.Detail = "MISSING", fmt.Sprintf("AGENT.md has %d revisions, want at least %d", count, datasetMailboxMinRevisions)
		return row
	}
	row.Status, row.ID = "EXISTING", "agent:"+datasetMailboxAgentSlug+"/AGENT.md"
	if created {
		row.Status = "CREATED"
	}
	return row
}

// datasetMailboxRevisions counts the recorded revisions of the demo agent's
// AGENT.md.
func datasetMailboxRevisions(client *cli.Client) (int, error) {
	resp, err := client.Get("/api/v1/memory/versions?limit=50&path=" + url.QueryEscape("agent:"+datasetMailboxAgentSlug+"/AGENT.md"))
	if err != nil {
		return 0, fmt.Errorf("list memory versions failed")
	}
	if err := cli.CheckError(resp); err != nil {
		return 0, fmt.Errorf("list memory versions: %w", err)
	}
	var out struct {
		Count int `json:"count" yaml:"count"`
	}
	if err := cli.ReadJSON(resp, &out); err != nil {
		return 0, fmt.Errorf("parse memory versions failed")
	}
	return out.Count, nil
}

// mailbox checks the mailbox demo read-only: the demo agent's AGENT.md has a
// revision history, and the group chat of the demo owner exists with the two
// demo members. The direct chats belong to other demo people and are private
// to them, so the owner's verifier does not read them. Queued rows drain as
// soon as the agent is free, so they are not part of the verdict.
func (v *datasetVerifier) mailbox() {
	agents, err := v.list("/api/v1/agents", "agents", "data")
	agentID := vfString(vfFind(agents, "slug", datasetMailboxAgentSlug), "id")
	if err == nil && agentID == "" {
		err = datasetHTTPStatus(404)
	}
	versions, verr := v.object("/api/v1/memory/versions?limit=50&path=" + url.QueryEscape("agent:"+datasetMailboxAgentSlug+"/AGENT.md"))
	if verr == nil {
		verr = err
	}
	var revisions []string
	if entries, ok := vfArray(versions["entries"]); ok && len(entries) >= datasetMailboxMinRevisions {
		for _, e := range entries {
			revisions = append(revisions, vfString(e, "id"))
		}
	}
	v.evidence("memory.revision-history", verr, revisions...)
	if v.owner == "" || v.actor != v.owner {
		v.row("mailbox.group-chat", "POLICY")
		v.rows[len(v.rows)-1].detail = "the group chat belongs to the demo owner"
		return
	}
	group := ""
	var perr error = err
	if agentID != "" {
		id := api.DemoMailboxChatID(v.ws, agentID, "group")
		people, e := v.list("/api/v1/chats/"+url.PathEscape(id)+"/participants", "participants")
		perr = e
		// The members are the team-chat people of this workspace, under
		// the addresses the team-chat seed gives them.
		team := map[string]bool{}
		for _, p := range teamSeedPeople(v.ws) {
			team[strings.ToLower(p.Email)] = true
		}
		members := 0
		for _, p := range people {
			if team[strings.ToLower(vfString(p, "email"))] {
				members++
			}
		}
		if members >= 2 && vfFind(people, "user_id", v.owner) != nil {
			group = id
		}
	}
	v.evidence("mailbox.group-chat", perr, group)
	v.row("mailbox.direct-chats", "POLICY")
	v.rows[len(v.rows)-1].detail = "direct chats are private to the demo people who wrote them"
}
