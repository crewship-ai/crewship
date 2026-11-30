package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

const gateExpiryPolicy = "approval gates expire after 60 min (product default)"

var refreshExpiredGate bool

func init() {
	seedCmd.Flags().BoolVar(&refreshExpiredGate, "refresh-expired-gate", false, "With the full dataset, request one new whole-run approval after the demo approval expires")
	seedCmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if !refreshExpiredGate {
			return nil
		}
		dataset, err := cmd.Flags().GetString("dataset")
		if err != nil || dataset != "full" {
			return errors.New("--refresh-expired-gate requires --dataset full")
		}
		return nil
	}
}

func datasetGateChatID(workspace, agent, copy string) string {
	sum := sha256.Sum256([]byte(workspace + "/" + agent + "/dispatch-gate/" + copy))
	return "c" + hex.EncodeToString(sum[:12])
}

const gatePrompt = "Confirm the dispatch review receipt in one sentence."

type toolGateCard struct {
	Anchor struct {
		Run     string `json:"run_id" yaml:"run_id"`
		Trigger string `json:"trigger_message_id" yaml:"trigger_message_id"`
	}
	Decision struct {
		Status    string
		ExpiresAt time.Time `json:"expires_at" yaml:"expires_at"`
		Source    struct{ Type, ID, Version string }
	}
}

func (p inboxProducer) toolGate(ctx context.Context, copy string) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox.gate.tool_call." + copy, Status: "EXISTING"}
	const crewSlug = "demo-dispatch-approvals"
	const agentSlug = "dispatch-review-clerk"
	crew, created, err := createOrResolve(p.c, "/api/v1/crews", map[string]string{"name": "Dispatch approvals", "slug": crewSlug, "description": producerMarker}, "/api/v1/crews?limit=500", crewSlug)
	if err != nil {
		return r, err
	}
	crewPath := "/api/v1/crews/" + url.PathEscape(crew)
	var fixture struct{ ID, Slug, Description string }
	if err = opsRequest(p.c, "GET", crewPath, nil, &fixture); err != nil {
		return r, err
	}
	if fixture.ID != crew || fixture.Slug != crewSlug || fixture.Description != producerMarker {
		return r, errors.New("gate crew differs from catalog")
	}
	if created {
		if err = opsRequest(p.c, "PUT", crewPath+"/policy", map[string]any{"autonomy_level": "guided", "behavior_mode": "block", "whole_run_approval": true, "reason": producerMarker}, nil); err != nil {
			return r, err
		}
	}
	var policy struct {
		Crew  string `json:"crew_id" yaml:"crew_id"`
		Level string `json:"autonomy_level" yaml:"autonomy_level"`
		Whole bool   `json:"whole_run_approval" yaml:"whole_run_approval"`
	}
	if err = opsRequest(p.c, "GET", crewPath+"/policy", nil, &policy); err != nil {
		return r, err
	}
	if policy.Crew != crew || policy.Level != "guided" || !policy.Whole {
		return r, errors.New("dedicated crew lacks whole-run approval")
	}
	agent, _, err := createOrResolve(p.c, "/api/v1/agents", map[string]any{"name": "Dispatch review clerk", "slug": agentSlug, "description": producerMarker, "crew_id": crew, "agent_role": "AGENT", "tool_profile": "CODING", "timeout_seconds": 120}, "/api/v1/agents?limit=500", agentSlug)
	if err != nil {
		return r, err
	}
	agentPath := "/api/v1/agents/" + url.PathEscape(agent)
	var identity struct {
		ID, Description, Slug string
		Crew                  string `json:"crew_id" yaml:"crew_id"`
	}
	if err = opsRequest(p.c, "GET", agentPath, nil, &identity); err != nil {
		return r, err
	}
	if identity.ID != agent || identity.Description != producerMarker || identity.Crew != crew || identity.Slug != agentSlug {
		return r, errors.New("gate agent differs from catalog")
	}
	return p.gateGenerations(ctx, agent, crew, copy, refreshExpiredGate)
}

func (p inboxProducer) gateGenerations(ctx context.Context, agent, crew, copy string, refresh bool) (datasetStepResult, error) {
	chat := datasetGateChatID(p.ws, agent, copy)
	maySend := true
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return datasetStepResult{Step: "inbox.gate.tool_call." + copy}, err
		}
		r, err := p.gateGeneration(ctx, agent, crew, copy, chat, maySend)
		if err != nil || r.Status != "POLICY" {
			return r, err
		}
		if seen[r.ID] {
			return r, errors.New("cyclic gate renewal receipts")
		}
		seen[r.ID] = true
		chat = datasetGateChatID(p.ws, agent, "open/after/"+r.ID)
		var chats []struct{ ID string }
		if err = opsRequest(p.c, "GET", "/api/v1/agents/"+url.PathEscape(agent)+"/chats?chat_id="+url.QueryEscape(chat), nil, &chats); err != nil {
			return r, err
		}
		if len(chats) > 1 || (len(chats) == 1 && chats[0].ID != chat) {
			return r, errors.New("unexpected renewal chat identity")
		}
		maySend = len(chats) == 0
		if maySend && !refresh {
			return r, nil
		}
		if maySend {
			refresh = false
		}
	}
}

func (p inboxProducer) gateGeneration(ctx context.Context, agent, crew, copy, chat string, maySend bool) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox.gate.tool_call." + copy, Status: "EXISTING"}
	agentPath := "/api/v1/agents/" + url.PathEscape(agent)
	var err error
	if err = opsRequest(p.c, "POST", agentPath+"/chats", map[string]string{"session_id": chat, "origin": "CLI"}, nil); err != nil {
		return r, err
	}
	read := func() (toolGateCard, error) {
		var card toolGateCard
		var page struct {
			Refs []toolGateCard
			More bool `json:"has_more" yaml:"has_more"`
		}
		if err := opsRequest(p.c, "GET", chatDecisionListPath(chat)+"?limit=100", nil, &page); err != nil {
			return card, err
		}
		if page.More {
			return card, errors.New("unexpected number of decisions in dedicated chat")
		}
		for _, row := range page.Refs {
			if row.Decision.Source.Type != "run_approval" {
				continue
			}
			if card.Decision.Source.ID != "" || row.Anchor.Run == "" || row.Anchor.Trigger == "" || row.Decision.Source.ID == "" || row.Decision.Source.Version == "" {
				return card, errors.New("ambiguous chat approval")
			}
			card = row
		}
		return card, nil
	}
	card, err := read()
	if err != nil {
		return r, err
	}
	path := "/api/v1/chats/" + url.PathEscape(chat)
	if card.Decision.Source.ID == "" {
		if !maySend {
			return r, errors.New("existing renewal chat lacks its approval receipt")
		}
		var transcript dispatchTranscript
		if err := opsRequest(p.c, "GET", path+"/messages?limit=5", nil, &transcript); err != nil {
			return r, err
		}
		if len(transcript.Messages) > 0 {
			return r, errors.New("gate chat already has a turn without an approval")
		}
		var pre struct {
			Agent string `json:"agent_id" yaml:"agent_id"`
			Gate  struct {
				Blocking bool
				Matches  bool `json:"rule_matches" yaml:"rule_matches"`
			}
		}
		if err := opsRequest(p.c, "GET", path+"/run-preflight", nil, &pre); err != nil {
			return r, err
		}
		if pre.Agent != agent || !pre.Gate.Blocking || !pre.Gate.Matches {
			return r, errors.New("chat preflight did not predict a blocking rule")
		}
		token, err := cli.WSTokenFromServer(p.c)
		if err != nil {
			return r, errors.New("cannot authenticate gate chat")
		}
		socket, err := cli.NewWSClient(p.c.BaseURL, token)
		if err != nil {
			return r, errors.New("cannot connect gate chat")
		}
		defer socket.Close()
		if err = socket.Subscribe("session:" + chat); err != nil {
			return r, errors.New("cannot subscribe to gate chat")
		}
		marker, err := os.OpenFile(filepath.Join(p.dir, "gate-"+chat), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return r, errors.New("gate submission reserved without receipt")
		}
		if err = marker.Close(); err != nil {
			return r, err
		}
		if err = socket.SendMessage("agent:"+agent, chat, gatePrompt, 1); err != nil {
			return r, errors.New("gate submission uncertain")
		}
		r.Status = "CREATED"
		for card.Decision.Source.ID == "" {
			select {
			case <-ctx.Done():
				return r, errors.New("no whole-run decision observed")
			case <-time.After(2 * time.Second):
			}
			card, err = read()
			if err != nil {
				return r, err
			}
		}
	}
	src := card.Decision.Source
	r.ID = src.ID
	changed, err := p.verifyAndDecideGate(chat, agent, crew, copy, card)
	if err != nil {
		return r, err
	}
	if changed {
		r.Status = "CREATED"
	}
	actual, err := read()
	if err != nil {
		return r, err
	}
	expected := "pending"
	status := "pending"
	if copy == "history" {
		expected = "rejected"
		status = "denied"
	}
	if actual.Decision.Source.ID != src.ID || actual.Anchor != card.Anchor {
		return r, errors.New("gate chat decision does not match expected disposition")
	}
	var approval gateApproval
	if err = opsRequest(p.c, "GET", "/api/v1/approvals/"+url.PathEscape(src.ID), nil, &approval); err != nil {
		return r, err
	}
	if approval.ID != src.ID || approval.Workspace != p.ws || approval.Kind != "tool_call" || approval.Crew != crew || approval.Agent != agent {
		return r, errors.New("approval does not match the chat decision")
	}
	if copy == "open" && actual.Decision.Status == "expired" {
		if !approval.defaultExpiry(actual.Decision.ExpiresAt, time.Now()) {
			return r, errors.New("gate expiry does not match its approval receipt")
		}
		r.Status = "POLICY"
		r.Detail = gateExpiryPolicy
		return r, nil
	}
	if actual.Decision.Status != expected || approval.Status != status {
		return r, errors.New("gate disposition does not match the chat decision")
	}
	if copy == "history" {
		if err := p.waitRejectedGate(ctx, card.Anchor.Run, agent, chat); err != nil {
			return r, err
		}
	}
	return r, nil
}

func (p inboxProducer) verifyAndDecideGate(chat, agent, crew, copy string, card toolGateCard) (bool, error) {
	var tr struct {
		Messages []struct{ ID, Role, Content string }
	}
	if err := opsRequest(p.c, "GET", "/api/v1/chats/"+url.PathEscape(chat)+"/messages?limit=500", nil, &tr); err != nil {
		return false, err
	}
	users := 0
	for _, m := range tr.Messages {
		if m.Role == "user" {
			users++
			if m.ID != card.Anchor.Trigger || m.Content != gatePrompt {
				return false, errors.New("approval belongs to another chat turn")
			}
		}
	}
	if users != 1 {
		return false, errors.New("missing unique gate trigger")
	}
	var run struct {
		ID, Kind  string
		Agent     string `json:"agent_id" yaml:"agent_id"`
		Chat      string `json:"chat_id" yaml:"chat_id"`
		Workspace string `json:"workspace_id" yaml:"workspace_id"`
	}
	if err := opsRequest(p.c, "GET", "/api/v1/runs/"+url.PathEscape(card.Anchor.Run), nil, &run); err != nil {
		return false, err
	}
	if run.ID != card.Anchor.Run || run.Agent != agent || run.Chat != chat || run.Workspace != p.ws || run.Kind != "agent" {
		return false, errors.New("gate run does not identify its demo chat")
	}
	src := card.Decision.Source
	var approval struct {
		ID, Kind, Status string
		Crew             string `json:"crew_id" yaml:"crew_id"`
		Agent            string `json:"agent_id" yaml:"agent_id"`
	}
	if err := opsRequest(p.c, "GET", "/api/v1/approvals/"+url.PathEscape(src.ID), nil, &approval); err != nil {
		return false, err
	}
	if approval.ID != src.ID || approval.Kind != "tool_call" || approval.Agent != agent || approval.Crew != crew {
		return false, errors.New("unexpected approval source")
	}
	if copy != "history" || card.Decision.Status != "pending" {
		return false, nil
	}
	if approval.Status != "pending" {
		return false, errors.New("approval has already been decided")
	}
	err := opsRequest(p.c.WithHeader("Idempotency-Key", "full-gate-reject-"+chat), "POST", chatDecisionSourcePath(chat, "run_approval", src.ID)+"/answer", map[string]any{"source_id": src.ID, "expected_version": src.Version, "action": "reject", "values": map[string]any{}}, nil)
	return err == nil, err
}

func (p inboxProducer) waitRejectedGate(ctx context.Context, id, agent, chat string) error {
	for {
		var run struct {
			ID, Status string
			Agent      string `json:"agent_id" yaml:"agent_id"`
			Chat       string `json:"chat_id" yaml:"chat_id"`
		}
		if err := opsRequest(p.c.WithContext(ctx), "GET", "/api/v1/runs/"+url.PathEscape(id), nil, &run); err != nil {
			return err
		}
		if run.ID != id || run.Agent != agent || run.Chat != chat {
			return errors.New("rejected gate run identity changed")
		}
		switch run.Status {
		case "FAILED", "CANCELLED":
			return nil
		case "QUEUED", "PENDING", "RUNNING", "WAITING":
		default:
			return errors.New("unexpected terminal status after rejecting gate")
		}
		select {
		case <-ctx.Done():
			return errors.New("rejected gate run has not stopped")
		case <-time.After(time.Second):
		}
	}
}

type gateApproval struct {
	ID, Kind, Status string
	Crew             string    `json:"crew_id" yaml:"crew_id"`
	Agent            string    `json:"agent_id" yaml:"agent_id"`
	Workspace        string    `json:"workspace_id" yaml:"workspace_id"`
	Created          time.Time `json:"created_at" yaml:"created_at"`
	Deadline         time.Time `json:"timeout_at" yaml:"timeout_at"`
}

func (a gateApproval) defaultExpiry(expires, now time.Time) bool {
	return (a.Status == "timeout" || a.Status == "pending") && !a.Created.IsZero() && a.Deadline.Equal(a.Created.Add(time.Hour)) && expires.Equal(a.Deadline) && !now.Before(a.Deadline)
}
