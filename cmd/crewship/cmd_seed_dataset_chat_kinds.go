package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/google/uuid"
)

const datasetStopPrompt = "Prepare a three-step overview of today's shipping work. Do not change any files or records."

// The channel's normal message producer atomically returns 201 for the
// first send and 200 for a replay of the same actor/client_id pair. Only
// the creator may submit a paid turn, even from different machines.
func claimDatasetTurn(c *cli.Client, channel, actor, key, notice string) (bool, error) {
	if channel == "" || actor == "" {
		return false, errors.New("missing demo channel or actor")
	}
	resp, err := c.Post("/api/v1/conversations/"+url.PathEscape(channel)+"/messages", map[string]string{"client_id": key, "content": notice})
	if err != nil {
		return false, errors.New("demo turn claim unconfirmed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return false, errors.New("demo turn claim refused")
	}
	var msg struct {
		ID     string
		Client string `json:"client_id" yaml:"client_id"`
		Room   string `json:"conversation_id" yaml:"conversation_id"`
		Author string `json:"author_user_id" yaml:"author_user_id"`
	}
	if cli.ReadJSON(resp, &msg) != nil || msg.ID == "" || msg.Client != key || msg.Room != channel || msg.Author != actor {
		return false, errors.New("invalid demo turn claim")
	}
	return resp.StatusCode == http.StatusCreated, nil
}

type datasetStopRun struct {
	ID, Status, Kind string
	Agent            string `json:"agent_id" yaml:"agent_id"`
	Chat             string `json:"chat_id" yaml:"chat_id"`
}

func (r datasetStopRun) cancelled(id, chat, agent string) bool {
	return id != "" && r.ID == id && r.Chat == chat && r.Agent == agent && r.Kind == "agent" && r.Status == "CANCELLED"
}

// A signed server can persist cancellation before delivering the socket receipt.
func confirmDatasetStop(ctx context.Context, c *cli.Client, run datasetStopRun) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c = c.WithContext(ctx)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		var terminal datasetStopRun
		if err := teamSeedJSON(c, "GET", "/api/v1/runs/"+url.PathEscape(run.ID), nil, &terminal); err != nil {
			return errors.New("cannot verify original stop demonstration")
		}
		if terminal.cancelled(run.ID, run.Chat, run.Agent) {
			return nil
		}
		if terminal.ID != run.ID || terminal.Chat != run.Chat || terminal.Agent != run.Agent || terminal.Kind != "agent" || terminal.Status != "RUNNING" {
			return errors.New("original demonstration did not finish cancelled")
		}
		select {
		case <-ctx.Done():
			return errors.New("cancelled run absent from history")
		case <-tick.C:
		}
	}
}

func seedDatasetInterruptedChat(ctx context.Context, c *cli.Client, actor, agent, channel string) (datasetStepResult, error) {
	chat := datasetChatID(c.GetWorkspaceID()+"/"+actor, agent, "interrupted-dispatch")
	row := datasetStepResult{Step: "chat.interrupted", Status: "MISSING", ID: chat}
	var opened struct{ ID string }
	if teamSeedJSON(c, "POST", "/api/v1/agents/"+url.PathEscape(agent)+"/chats", map[string]string{"session_id": chat, "origin": "CLI"}, &opened) != nil || opened.ID != chat {
		return row, errors.New("could not confirm dedicated stop chat")
	}
	// A later user turn in this same chat must never be cancelled.
	classify := func() (string, error) {
		messages, err := fetchChatMessages(c, chat)
		if err != nil {
			return "", errors.New("cannot read dedicated stop chat")
		}
		state := "empty"
		for _, m := range messages {
			if m["role"] == "user" {
				content, _ := retryContent(m)
				if state != "empty" || content != datasetStopPrompt {
					return "edited", nil
				}
				state = "sent"
			}
		}
		return state, nil
	}
	findRun := func() (datasetStopRun, error) {
		for page := 1; ; page++ {
			var runs struct {
				Data       []datasetStopRun
				Pagination struct {
					Pages int `json:"total_pages" yaml:"total_pages"`
				}
			}
			path := fmt.Sprintf("/api/v1/runs?agent_id=%s&limit=100&page=%d", url.QueryEscape(agent), page)
			if teamSeedJSON(c, "GET", path, nil, &runs) != nil {
				return datasetStopRun{}, errors.New("cannot verify cancellation in run history")
			}
			for _, r := range runs.Data {
				if r.Agent == agent && r.Chat == chat && r.Kind == "agent" {
					return r, nil
				}
			}
			if page >= runs.Pagination.Pages {
				return datasetStopRun{}, nil
			}
		}
	}
	state, err := classify()
	if err != nil {
		return row, err
	}
	if state != "empty" {
		if state == "sent" {
			run, e := findRun()
			if e != nil {
				return row, e
			}
			if run.cancelled(run.ID, chat, agent) {
				row.Status = "EXISTING"
				return row, nil
			}
		}
		return row, errors.New("existing conversation preserved; cancellation unconfirmed")
	}
	token, err := cli.WSTokenFromServer(c)
	if err != nil {
		return row, errors.New("cannot authenticate stop demonstration")
	}
	ws, err := cli.NewWSClient(c.BaseURL, token)
	if err != nil {
		return row, errors.New("cannot connect stop demonstration")
	}
	defer ws.Close()
	if ws.Subscribe("session:"+chat) != nil {
		return row, errors.New("cannot subscribe to stop demonstration")
	}
	first, err := claimDatasetTurn(c, channel, actor, "demo-stop-"+chat, "I asked for today's shipping overview and stopped the answer halfway, so you can see how an interrupted reply looks.")
	if err != nil {
		return row, err
	}
	if !first {
		return row, errors.New("original stop demonstration retained; cancellation unconfirmed")
	}
	if err := sendRunMessage(ws, "agent:"+agent, chat, datasetStopPrompt, 1); err != nil {
		return row, errors.New("original stop demonstration submission uncertain")
	}
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline.Done():
			return row, errors.New("stop demonstration did not reach a running state")
		case <-tick.C:
		}
		state, err = classify()
		if err != nil {
			return row, err
		}
		if state == "edited" {
			return row, errors.New("dedicated stop chat edited; preserving activity")
		}
		if state != "sent" {
			continue
		}
		run, err := findRun()
		if err != nil {
			return row, err
		}
		if run.ID == "" {
			continue
		}
		if run.Status != "RUNNING" {
			return row, errors.New("demonstration finished before cancellation")
		}
		request := uuid.NewString()
		if ws.CancelOwnMessageWithID(chat, request) != nil {
			return row, errors.New("cannot submit stop request")
		}
		if err := confirmDatasetStop(ctx, c, run); err != nil {
			return row, err
		}
		row.Status = "CREATED"
		return row, nil
	}
}

func datasetCompletedTool(parts []any) bool {
	calls := map[string]bool{}
	for _, v := range parts {
		p := eventMeta(v)
		meta := eventMeta(p["metadata"])
		switch p["type"] {
		case "tool_call":
			id := metaStr(p, "tool_id")
			if id == "" {
				id = metaStr(meta, "tool_id")
			}
			if id != "" {
				calls[id] = true
			}
		case "tool_result":
			id := metaStr(p, "tool_id")
			if id == "" {
				id = metaStr(meta, "tool_use_id")
			}
			if id == "" {
				id = metaStr(meta, "tool_id")
			}
			if calls[id] && meta["is_error"] != true {
				return true
			}
		}
	}
	return false
}

func datasetHistoryKinds(c *cli.Client, actor, lead, casey string) ([]datasetStepResult, error) {
	id := func(a, s string) string { return datasetChatID(c.GetWorkspaceID()+"/"+actor, a, s) }
	sheet := id(lead, "sheet-quote")
	ask := id(casey, "form-delivery")
	rows := []datasetStepResult{
		{Step: "chat.ask-pending", Status: "POLICY", Detail: "pending ask form is not persisted by the product"},
		{Step: "chat.ask-answered", Status: "MISSING", ID: ask},
		{Step: "chat.artifact", Status: "MISSING", ID: sheet},
		{Step: "chat.tool-call", Status: "MISSING", ID: sheet},
	}
	var page struct{ ID, Slug string }
	if teamSeedJSON(c, "GET", "/api/v1/pages/cenova-nabidka", nil, &page) != nil || page.ID == "" || page.Slug != "cenova-nabidka" {
		return rows, errors.New("cannot open the demonstration workbook")
	}
	for _, chat := range []string{ask, sheet} {
		msgs, err := fetchChatMessages(c, chat)
		if err != nil {
			return rows, errors.New("cannot read chat evidence")
		}
		matched := false
		for _, m := range msgs {
			switch m["role"] {
			case "user":
				meta := eventMeta(m["metadata"])
				if chat == ask {
					form := eventMeta(meta["ask_submission"])
					values := eventMeta(form["values"])
					matched = form["form_id"] == "check-form" && metaStr(form, "submission_id") != "" && values["record"] == "FORM-103"
				} else {
					ref := eventMeta(meta["page_context"])
					matched = metaStr(ref, "page_id") == page.ID && ref["slug"] == page.Slug && metaStr(ref, "snapshot_at") != ""
				}
			case "assistant":
				if !matched || metaStr(m, "run_id") == "" {
					continue
				}
				content := metaStr(m, "content")
				if chat == ask && strings.Contains(content, "FORM-103") {
					rows[1].Status = "EXISTING"
				}
				if chat == sheet && (sheetQuantity.MatchString(strings.TrimSpace(content)) || sheetPrice.MatchString(strings.TrimSpace(content))) {
					rows[2].Status = "EXISTING"
					parts, _ := m["parts"].([]any)
					if datasetCompletedTool(parts) {
						rows[3].Status = "EXISTING"
					}
				}
			}
		}
	}
	for _, r := range rows {
		if r.Status == "MISSING" {
			return rows, errors.New("missing durable chat evidence")
		}
	}
	return rows, nil
}
