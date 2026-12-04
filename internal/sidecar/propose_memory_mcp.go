package sidecar

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// propose_memory: Chat v5 "Remember from this chat".
//
// The person asks the agent to read the chat for things worth remembering.
// The agent answers with ONE call of this tool listing what it suggests and
// where each line belongs. The tool only shapes the suggestion: it validates
// the lines, marks the ones that look like a password or key, and returns
// them with a proposal id. It never writes memory. The chat renders a card
// from this call's result; the person edits it and saves through the memory
// API (POST /api/v1/agents/{agentId}/chats/{chatId}/memory-saves), whose
// write paths refuse secrets again.
//
// It is served on crewship-notify, the server injected into every adapter's
// MCP configuration (Claude Code, Codex, OpenCode), for the same reason as
// ask_person: no adapter learns a new shape.

const (
	proposeMemoryToolName = "propose_memory"
	proposeMemoryMaxItems = 12
	proposeMemoryMaxRunes = 500
)

// proposeMemoryDestinations are where a suggested line can be saved:
// the agent's own memory, the person's notes for this agent, or the crew's
// shared memory.
var proposeMemoryDestinations = map[string]bool{"agent": true, "you": true, "crew": true}

const proposeMemoryEndTurn = "The suggestions are now shown to the person as a card in this chat. Nothing is saved " +
	"until they choose. End your turn now with at most one short sentence; do not repeat the list."

const proposeMemoryNothing = "Nothing to suggest is shown to the person as \"Nothing new to remember from this chat.\" " +
	"End your turn now with at most one short sentence."

var proposeMemoryMCPSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"items": {
			"type": "array",
			"maxItems": 12,
			"description": "What you suggest remembering, most useful first. An empty list means there is nothing new to remember.",
			"items": {
				"type": "object",
				"properties": {
					"text": {"type": "string", "description": "One fact or preference as one plain sentence, max 500 characters. Never a password, key, token or other secret."},
					"destination": {"type": "string", "enum": ["agent", "you", "crew"], "description": "agent: your own memory (how you work, facts for your tasks). you: about the person you are talking with (their preferences), only they see it. crew: useful to every agent of the crew."}
				},
				"required": ["text", "destination"],
				"additionalProperties": false
			}
		}
	},
	"required": ["items"],
	"additionalProperties": false
}`)

var proposeMemoryMCPTool = memoryMCPToolDescriptor{
	Name: proposeMemoryToolName,
	Description: "Suggest what to remember from this chat. Call it ONLY when the person asked you to remember " +
		"from this chat (the request says so). List durable facts, decisions and preferences worth keeping for " +
		"later chats, each with where it belongs. The person reviews, edits and saves them; this tool saves " +
		"nothing. Leave out anything already in your memory, small talk, one-off details and every secret " +
		"(passwords, keys, tokens). Call it once for every such request, even if you proposed before in this chat; " +
		"use an empty list only when there is nothing to remember.",
	InputSchema: proposeMemoryMCPSchema,
}

type proposeMemoryItem struct {
	Text        string `json:"text"`
	Destination string `json:"destination"`
}

type proposeMemoryArgs struct {
	Items []proposeMemoryItem `json:"items"`
}

// proposedMemoryItem is one line of the card. Secret lines are kept (the
// person sees what was left out and why) but can never be saved.
type proposedMemoryItem struct {
	Text        string `json:"text"`
	Destination string `json:"destination"`
	Secret      bool   `json:"secret,omitempty"`
}

// memoryLineLooksSecret is the propose-time guard: a credential said in words
// or a key format the scrubber knows, in the line or in its guard form (no
// invisible characters, full-width forms folded), as the memory write paths
// read it.
func memoryLineLooksSecret(text string) bool {
	s := scrubber.New()
	guard := memory.GuardForm(text)
	return memory.StatesCredential(text) || memory.StatesCredential(guard) || s.ContainsSecret(text) || s.ContainsSecret(guard)
}

// normalizeProposeMemory validates the model's arguments. Errors name the
// item and the limit so a retry can fix them.
func normalizeProposeMemory(args proposeMemoryArgs) ([]proposedMemoryItem, error) {
	if len(args.Items) > proposeMemoryMaxItems {
		return nil, fmt.Errorf("suggest at most %d items", proposeMemoryMaxItems)
	}
	out := make([]proposedMemoryItem, 0, len(args.Items))
	seen := map[string]bool{}
	for i, item := range args.Items {
		text := strings.Join(strings.Fields(item.Text), " ")
		destination := strings.ToLower(strings.TrimSpace(item.Destination))
		switch {
		case text == "":
			return nil, fmt.Errorf("item %d has no text", i+1)
		case !utf8.ValidString(text):
			return nil, fmt.Errorf("item %d is not valid UTF-8", i+1)
		case utf8.RuneCountInString(text) > proposeMemoryMaxRunes:
			return nil, fmt.Errorf("item %d is longer than %d characters", i+1, proposeMemoryMaxRunes)
		case !proposeMemoryDestinations[destination]:
			return nil, fmt.Errorf("item %d destination must be agent, you or crew", i+1)
		}
		if seen[text] {
			continue
		}
		seen[text] = true
		out = append(out, proposedMemoryItem{Text: text, Destination: destination, Secret: memoryLineLooksSecret(text)})
	}
	return out, nil
}

func newProposalID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return "mp_" + hex.EncodeToString(b[:])
}

// proposeMemory shapes the suggestion and returns it. It needs a recognised
// agent (checked by the caller) and nothing else: it reads and writes no
// state.
func (s *Server) proposeMemory(raw json.RawMessage) (int, []byte) {
	var args proposeMemoryArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return http.StatusBadRequest, mustJSON(map[string]string{"error": "invalid arguments: " + err.Error()})
		}
	}
	items, err := normalizeProposeMemory(args)
	if err != nil {
		return http.StatusBadRequest, mustJSON(map[string]string{"error": err.Error()})
	}
	id := newProposalID()
	if id == "" {
		return http.StatusInternalServerError, mustJSON(map[string]string{"error": "could not create a proposal id"})
	}
	status, next := "proposed", proposeMemoryEndTurn
	if len(items) == 0 {
		status, next = "nothing", proposeMemoryNothing
	}
	return http.StatusOK, mustJSON(map[string]any{
		"status":      status,
		"proposal_id": id,
		"items":       items,
		"end_turn":    true,
		"next":        next,
	})
}
