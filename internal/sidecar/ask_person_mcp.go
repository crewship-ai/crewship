package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// ask_person: a question with options, provided by Crewship for every runtime
// (B6).
//
// Claude Code in --print mode has no way to ask the person a question with
// options, and Codex exec and OpenCode run have none either. Every turn is a
// separate CLI process, so the honest shape for all three is the same: the
// agent calls this tool, Crewship records the question as a TEXT escalation
// carrying the options (the same source the chat card, the Inbox and the
// decision answer route already share), and the tool returns AT ONCE telling
// the agent to end its turn. The person's choice then arrives as the next user
// message of the chat, which every adapter already delivers identically.
//
// It is served on the crewship-notify MCP server — the server whose job is
// "reach a person" — so it reaches Claude Code, Codex and OpenCode through the
// injection that server already has in every adapter's MCP config
// (internal/orchestrator/mcp_notify_inject.go). No adapter learns a new shape.
//
// It deliberately does NOT long-poll like /escalate. A blocked tool call keeps
// a CLI process and its container slot alive while a person is at lunch, and
// the escalation lifecycle already documents what happens to an answer that
// arrives after the agent stopped waiting: it never reaches that run. Ending
// the turn and resuming with the answer as a new turn has no such gap.

const (
	askPersonToolName     = "ask_person"
	askPersonQuestionMax  = 240
	askPersonContextMax   = 2000
	askPersonMinOptions   = 2
	askPersonMaxOptions   = 6
	askPersonLabelMax     = 80
	askPersonDescMax      = 200
	askPersonMetadataKind = "ask_person"
)

// askPersonEndTurn is what the agent reads after a successful call. It is the
// whole pause contract, so it is imperative and says where the answer comes
// from; an agent told only "asked" tends to guess the answer and carry on.
const askPersonEndTurn = "The question is now shown to the person in this chat. End your turn now: reply with " +
	"one short sentence saying what you asked, and do nothing else. Do not guess the answer, do not ask the same " +
	"question again in text, and do not take actions that depend on it. The person's answer arrives as the next " +
	"message in this chat, and you continue from there."

var askPersonMCPSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"question": {
			"type": "string",
			"description": "The question, as the person should read it. One sentence, max 240 characters."
		},
		"options": {
			"type": "array",
			"minItems": 2,
			"maxItems": 6,
			"description": "The answers the person can pick from, best first.",
			"items": {
				"type": "object",
				"properties": {
					"label": {"type": "string", "description": "The answer itself, max 80 characters."},
					"description": {"type": "string", "description": "Optional one line on why or what it means, max 200 characters."},
					"recommended": {"type": "boolean", "description": "Mark at most one option as your recommendation."}
				},
				"required": ["label"],
				"additionalProperties": false
			}
		},
		"allow_other": {
			"type": "boolean",
			"description": "Let the person type a different answer (default true)."
		},
		"context": {
			"type": "string",
			"description": "Optional detail for the person, max 2000 characters."
		}
	},
	"required": ["question", "options"],
	"additionalProperties": false
}`)

var askPersonMCPTool = memoryMCPToolDescriptor{
	Name: askPersonToolName,
	Description: "Ask the person you are working for a question with a few answers to choose from, when you " +
		"cannot continue well without their decision (who should do something, which option to take, what " +
		"they meant). The person sees a card with numbered options in this chat and in their Inbox. After this " +
		"call returns, END YOUR TURN: the answer arrives as the next message in this chat. Use it for real " +
		"decisions only, not for confirmation of things you can decide yourself. Do not shell out to curl — " +
		"call this tool directly.",
	InputSchema: askPersonMCPSchema,
}

type askPersonOptionArgs struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

type askPersonArgs struct {
	Question   string                `json:"question"`
	Options    []askPersonOptionArgs `json:"options"`
	AllowOther *bool                 `json:"allow_other"`
	Context    string                `json:"context"`
}

type askPersonMetadata struct {
	Kind       string                `json:"kind"`
	Version    int                   `json:"version"`
	Options    []askPersonOptionArgs `json:"options"`
	AllowOther bool                  `json:"allow_other"`
}

// normalizeAskPerson validates the model's arguments and returns the trimmed
// question and the metadata the escalation carries. Errors are written for the
// model: each names the field and the limit so a retry can fix it.
func normalizeAskPerson(args askPersonArgs) (string, askPersonMetadata, error) {
	question := strings.TrimSpace(args.Question)
	if question == "" {
		return "", askPersonMetadata{}, fmt.Errorf("question required")
	}
	if utf8.RuneCountInString(question) > askPersonQuestionMax {
		return "", askPersonMetadata{}, fmt.Errorf("question is longer than %d characters", askPersonQuestionMax)
	}
	if len(args.Options) < askPersonMinOptions || len(args.Options) > askPersonMaxOptions {
		return "", askPersonMetadata{}, fmt.Errorf("give between %d and %d options", askPersonMinOptions, askPersonMaxOptions)
	}
	if utf8.RuneCountInString(args.Context) > askPersonContextMax {
		return "", askPersonMetadata{}, fmt.Errorf("context is longer than %d characters", askPersonContextMax)
	}
	meta := askPersonMetadata{Kind: askPersonMetadataKind, Version: 1, AllowOther: args.AllowOther == nil || *args.AllowOther}
	seen := map[string]bool{}
	recommended := 0
	for i, option := range args.Options {
		label := strings.TrimSpace(option.Label)
		description := strings.TrimSpace(option.Description)
		switch {
		case label == "":
			return "", askPersonMetadata{}, fmt.Errorf("option %d has no label", i+1)
		case utf8.RuneCountInString(label) > askPersonLabelMax:
			return "", askPersonMetadata{}, fmt.Errorf("option %d label is longer than %d characters", i+1, askPersonLabelMax)
		case utf8.RuneCountInString(description) > askPersonDescMax:
			return "", askPersonMetadata{}, fmt.Errorf("option %d description is longer than %d characters", i+1, askPersonDescMax)
		case seen[label]:
			return "", askPersonMetadata{}, fmt.Errorf("option %d repeats the label %q", i+1, label)
		}
		seen[label] = true
		if option.Recommended {
			recommended++
		}
		meta.Options = append(meta.Options, askPersonOptionArgs{Label: label, Description: description, Recommended: option.Recommended})
	}
	if recommended > 1 {
		return "", askPersonMetadata{}, fmt.Errorf("mark at most one option as recommended")
	}
	return question, meta, nil
}

// askPersonInboxContext renders the options as text for surfaces that show
// only the escalation's context (the Inbox body, the crew escalations list),
// so a person answering there sees the same choices as the chat card.
func askPersonInboxContext(meta askPersonMetadata, extra string) string {
	var b strings.Builder
	if extra = strings.TrimSpace(extra); extra != "" {
		b.WriteString(extra)
		b.WriteString("\n\n")
	}
	b.WriteString("Options:\n")
	for i, option := range meta.Options {
		fmt.Fprintf(&b, "%d. %s", i+1, option.Label)
		if option.Recommended {
			b.WriteString(" (recommended)")
		}
		if option.Description != "" {
			b.WriteString(" — ")
			b.WriteString(option.Description)
		}
		b.WriteString("\n")
	}
	if meta.AllowOther {
		b.WriteString("Or answer in your own words.\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// askPerson records the question and returns the end-turn instruction. The
// identity, chat, run and crew come from the bearer token and IPC config, the
// same way /escalate resolves them — never from the arguments.
func (s *Server) askPerson(r *http.Request, raw json.RawMessage) (int, []byte) {
	if s.ipc == nil {
		return http.StatusServiceUnavailable, mustJSON(map[string]string{"error": "IPC not configured"})
	}
	agentID, slug, runID, present, matched := s.actingRunIdentity(r)
	if s.ipc.AgentRunKey != "" && (!present || !matched || runID == "") {
		return http.StatusForbidden, mustJSON(map[string]string{"error": "ask_person needs this run's agent token"})
	}
	if present && !matched {
		return http.StatusForbidden, mustJSON(map[string]string{"error": "unrecognized agent token"})
	}
	if !present {
		if s.tokenlessDowngrade(r) {
			return http.StatusForbidden, mustJSON(map[string]string{"error": "per-agent token required"})
		}
		agentID, slug = s.ipc.AgentID, s.ipc.AgentSlug
	}
	if agentID == "" && slug == "" {
		return http.StatusForbidden, mustJSON(map[string]string{"error": "unrecognized agent token"})
	}
	var args askPersonArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return http.StatusBadRequest, mustJSON(map[string]string{"error": "invalid arguments: " + err.Error()})
		}
	}
	question, meta, err := normalizeAskPerson(args)
	if err != nil {
		return http.StatusBadRequest, mustJSON(map[string]string{"error": err.Error()})
	}
	metadata, err := json.Marshal(meta)
	if err != nil {
		return http.StatusInternalServerError, mustJSON(map[string]string{"error": "could not encode options"})
	}
	body, err := json.Marshal(map[string]string{
		"from_slug":      slug,
		"reason":         question,
		"context":        askPersonInboxContext(meta, args.Context),
		"type":           "TEXT",
		"metadata":       string(metadata),
		"crew_id":        s.ipc.CrewID,
		"workspace_id":   s.ipc.WorkspaceID,
		"chat_id":        s.requestChatID(r),
		"source_run_id":  runID,
		"actor_agent_id": agentID,
	})
	if err != nil {
		return http.StatusInternalServerError, mustJSON(map[string]string{"error": "could not encode the question"})
	}
	status, created, err := s.createEscalation(r.Context(), body, runID, bearerToken(r))
	if err != nil {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "could not ask the person: " + err.Error()})
	}
	if status != http.StatusCreated {
		return status, created
	}
	var result struct {
		ID string `json:"escalation_id"`
	}
	if json.Unmarshal(created, &result) != nil || result.ID == "" {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "missing question id in response"})
	}
	return http.StatusOK, mustJSON(map[string]any{
		"status":      "asked",
		"question_id": result.ID,
		"end_turn":    true,
		"next":        askPersonEndTurn,
	})
}

// createEscalation posts an escalation to crewshipd and returns its status and
// body without waiting for an answer.
func (s *Server) createEscalation(ctx context.Context, body []byte, runID, runToken string) (int, []byte, error) {
	createCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(createCtx, http.MethodPost, s.ipc.BaseURL+"/api/v1/internal/escalations", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", s.ipc.Token)
	if runID != "" {
		req.Header.Set("X-Crewship-Run-Token", runToken)
	}
	resp, err := s.ipc.client(ipcClient).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, data, nil
}
