package main

// `crewship chat memory …`: the Chat v5 "Remember from this chat" card from
// the terminal.
//
//	crewship chat memory remember <chat> [--since-last-save]  send_message with metadata memory_review
//	crewship chat memory proposal <chat> [--proposal mp_…]    the agent's propose_memory result, from the chat history
//	crewship chat memory saves <chat>                         GET    /api/v1/agents/{agentId}/chats/{chatId}/memory-saves
//	crewship chat memory save <chat> [--only --to --edit]     POST   /api/v1/agents/{agentId}/chats/{chatId}/memory-saves
//	crewship chat memory undo <chat> <save-id>                DELETE /api/v1/agents/{agentId}/chats/{chatId}/memory-saves/{saveId}

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// chatMemoryReviewText is the user message of a review request, the same
// words the web chat sends (lib/chat-v5-api.ts MEMORY_REVIEW_TEXT).
const chatMemoryReviewText = "Remember from this chat"

// chatMemoryDestinations are where a line can be saved: the agent's memory,
// the person's notes (About you) or the crew's memory.
var chatMemoryDestinations = map[string]bool{"agent": true, "you": true, "crew": true}

// chatMemoryProposalItem is one line of a propose_memory result.
type chatMemoryProposalItem struct {
	Text        string `json:"text" yaml:"text"`
	Destination string `json:"destination" yaml:"destination"`
	Secret      bool   `json:"secret" yaml:"secret"`
}

// chatMemoryProposal is the agent's propose_memory result, as the card reads it.
type chatMemoryProposal struct {
	ChatID     string                   `json:"chat_id" yaml:"chat_id"`
	MessageID  string                   `json:"message_id" yaml:"message_id"`
	Status     string                   `json:"status" yaml:"status"`
	ProposalID string                   `json:"proposal_id" yaml:"proposal_id"`
	Items      []chatMemoryProposalItem `json:"items" yaml:"items"`
}

// chatMemorySavedItem mirrors internal/api chatMemorySavedItem.
type chatMemorySavedItem struct {
	Destination string `json:"destination" yaml:"destination"`
	Entry       string `json:"entry" yaml:"entry"`
	MutationID  string `json:"mutation_id,omitempty" yaml:"mutation_id,omitempty"`
	Added       bool   `json:"added" yaml:"added"`
}

// chatMemorySave mirrors internal/api ChatMemorySave.
type chatMemorySave struct {
	ID          string                `json:"id" yaml:"id"`
	OperationID string                `json:"operation_id" yaml:"operation_id"`
	State       string                `json:"state" yaml:"state"`
	Items       []chatMemorySavedItem `json:"items" yaml:"items"`
	Counts      map[string]int        `json:"counts" yaml:"counts"`
	SavedAt     string                `json:"saved_at,omitempty" yaml:"saved_at,omitempty"`
	UndoneAt    string                `json:"undone_at,omitempty" yaml:"undone_at,omitempty"`
	Idempotent  bool                  `json:"idempotent,omitempty" yaml:"idempotent,omitempty"`
}

// chatMemorySaveList mirrors internal/api ChatMemorySaveList.
type chatMemorySaveList struct {
	Saves       []chatMemorySave `json:"saves" yaml:"saves"`
	LastSavedAt *string          `json:"last_saved_at" yaml:"last_saved_at"`
}

// chatMemoryRememberSent is the machine form of `chat memory remember`.
type chatMemoryRememberSent struct {
	ChatID    string `json:"chat_id" yaml:"chat_id"`
	Scope     string `json:"scope" yaml:"scope"`
	Since     string `json:"since,omitempty" yaml:"since,omitempty"`
	Confirmed bool   `json:"confirmed" yaml:"confirmed"`
}

func chatMemorySavesPath(agentID, chatID string) string {
	return "/api/v1/agents/" + url.PathEscape(agentID) + "/chats/" + url.PathEscape(chatID) + "/memory-saves"
}

func chatMemoryDestinationLabel(dest string) string {
	switch dest {
	case "you":
		return "about you"
	case "crew":
		return "for the crew"
	}
	return "about the agent"
}

// chatMemorySaveOperationID is the card's operation id: the proposal id for
// the first save, then `~1`, `~2`… for each save after an Undo (the server
// refuses to replay an undone operation id). Same rule as the web card.
func chatMemorySaveOperationID(proposalID string, attempt int) string {
	if attempt == 0 {
		return proposalID
	}
	prefix := proposalID
	if len(prefix) > 56 {
		prefix = prefix[:56]
	}
	return prefix + "~" + strconv.Itoa(attempt)
}

func chatMemoryIsSaveOf(operationID, proposalID string) bool {
	prefix := proposalID
	if len(prefix) > 56 {
		prefix = prefix[:56]
	}
	return operationID == proposalID || strings.HasPrefix(operationID, prefix+"~")
}

// parseMemoryProposal reads a propose_memory result from a tool_result part:
// the tool's JSON, or the MCP text content wrapping it.
func parseMemoryProposal(content string) (*chatMemoryProposal, bool) {
	var direct struct {
		Status     string                   `json:"status" yaml:"status"`
		ProposalID string                   `json:"proposal_id" yaml:"proposal_id"`
		Items      []chatMemoryProposalItem `json:"items" yaml:"items"`
		Content    []struct {
			Type string `json:"type" yaml:"type"`
			Text string `json:"text" yaml:"text"`
		} `json:"content" yaml:"content"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(content)), &direct) != nil {
		return nil, false
	}
	if strings.HasPrefix(direct.ProposalID, "mp_") && (direct.Status == "proposed" || direct.Status == "nothing") {
		return &chatMemoryProposal{Status: direct.Status, ProposalID: direct.ProposalID, Items: direct.Items}, true
	}
	for _, c := range direct.Content {
		if c.Type == "text" {
			if p, ok := parseMemoryProposal(c.Text); ok {
				return p, true
			}
		}
	}
	return nil, false
}

// chatMemoryProposals are the chat's propose_memory results, oldest first.
func chatMemoryProposals(client *cli.Client, chatID string) ([]chatMemoryProposal, error) {
	var history struct {
		Messages []struct {
			ID    string `json:"id" yaml:"id"`
			Parts []struct {
				Type    string `json:"type" yaml:"type"`
				Content string `json:"content" yaml:"content"`
			} `json:"parts" yaml:"parts"`
		} `json:"messages" yaml:"messages"`
	}
	if err := getJSON(client, "/api/v1/chats/"+url.PathEscape(chatID)+"/messages", &history); err != nil {
		return nil, err
	}
	var out []chatMemoryProposal
	for _, m := range history.Messages {
		for _, p := range m.Parts {
			if p.Type != "tool_result" {
				continue
			}
			if prop, ok := parseMemoryProposal(p.Content); ok {
				prop.ChatID, prop.MessageID = chatID, m.ID
				out = append(out, *prop)
			}
		}
	}
	return out, nil
}

// pickMemoryProposal is the proposal named by id, or the newest one.
func pickMemoryProposal(all []chatMemoryProposal, chatID, id string) (*chatMemoryProposal, error) {
	if len(all) == 0 {
		return nil, fmt.Errorf("chat %s has no memory suggestions yet; ask for some with 'crewship chat memory remember %s'", chatID, chatID)
	}
	if id == "" {
		return &all[len(all)-1], nil
	}
	for i := range all {
		if all[i].ProposalID == id {
			return &all[i], nil
		}
	}
	return nil, fmt.Errorf("chat %s has no memory suggestion %s", chatID, id)
}

// parseLineNumbers reads "1,3" (1-based) against n lines.
func parseLineNumbers(spec string, n int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i, err := strconv.Atoi(part)
		if err != nil || i < 1 || i > n {
			return nil, fmt.Errorf("line %q is not one of 1–%d", part, n)
		}
		out[i-1] = true
	}
	return out, nil
}

// parseLineAssignments reads repeated N=value flags against n lines.
func parseLineAssignments(flag string, values []string, n int) (map[int]string, error) {
	out := map[int]string{}
	for _, v := range values {
		num, val, ok := strings.Cut(v, "=")
		if !ok {
			return nil, fmt.Errorf("--%s %q: use LINE=VALUE, for example --%s 2=%s", flag, v, flag, map[string]string{"to": "crew", "edit": "\"new text\""}[flag])
		}
		i, err := strconv.Atoi(strings.TrimSpace(num))
		if err != nil || i < 1 || i > n {
			return nil, fmt.Errorf("--%s %q: line %q is not one of 1–%d", flag, v, num, n)
		}
		out[i-1] = val
	}
	return out, nil
}

// chatMemoryLinesToSave applies --only, --to and --edit to the proposal the
// way the card does: secret lines are never sent, and an edited line is
// checked again by the server's secret guard.
func chatMemoryLinesToSave(items []chatMemoryProposalItem, only string, to, edit []string) ([]map[string]string, error) {
	n := len(items)
	chosen := map[int]bool{}
	if strings.TrimSpace(only) != "" {
		var err error
		if chosen, err = parseLineNumbers(only, n); err != nil {
			return nil, fmt.Errorf("--only: %w", err)
		}
	}
	dests, err := parseLineAssignments("to", to, n)
	if err != nil {
		return nil, err
	}
	edits, err := parseLineAssignments("edit", edit, n)
	if err != nil {
		return nil, err
	}
	var lines []map[string]string
	for i, item := range items {
		if len(chosen) > 0 && !chosen[i] {
			continue
		}
		if item.Secret {
			if chosen[i] || edits[i] != "" {
				return nil, fmt.Errorf("line %d looks like a secret and is never saved to memory", i+1)
			}
			continue
		}
		text := item.Text
		if e, ok := edits[i]; ok {
			text = e
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		dest := item.Destination
		if d, ok := dests[i]; ok {
			dest = strings.TrimSpace(d)
		}
		if !chatMemoryDestinations[dest] {
			return nil, fmt.Errorf("line %d: destination %q is not agent, you or crew", i+1, dest)
		}
		lines = append(lines, map[string]string{"text": text, "destination": dest})
	}
	if len(lines) == 0 {
		return nil, errors.New("no lines to save")
	}
	return lines, nil
}

func describeChatMemorySave(s chatMemorySave) string {
	keys := make([]string, 0, len(s.Counts))
	for k := range s.Counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		order := map[string]int{"agent": 0, "you": 1, "crew": 2}
		return order[keys[i]] < order[keys[j]]
	})
	var parts []string
	total := 0
	for _, k := range keys {
		if c := s.Counts[k]; c > 0 {
			total += c
			parts = append(parts, fmt.Sprintf("%d %s", c, chatMemoryDestinationLabel(k)))
		}
	}
	noun := "things"
	if total == 1 {
		noun = "thing"
	}
	return fmt.Sprintf("%d %s · %s", total, noun, strings.Join(parts, ", "))
}

var chatMemoryCmd = &cobra.Command{
	Use:   "memory",
	Short: "Remember from this chat: ask the agent for suggestions, save them, undo a save",
	Long: `The web chat's "Remember from this chat" card from the terminal.

'remember' asks the chat's agent to read the chat and suggest what to keep.
The agent answers with a suggestion (the card); it writes nothing.
'proposal' shows that suggestion, 'save' writes the lines you choose (to
the agent's memory, your own notes, or the crew's memory), 'saves' lists
what was saved from the chat and 'undo' takes one save back out.

Examples:
  crewship chat memory remember c_abc123
  crewship chat memory proposal c_abc123
  crewship chat memory save c_abc123 --only 1,2 --to 2=crew
  crewship chat memory undo c_abc123 cms_0123abcd`,
}

var chatMemoryRememberCmd = &cobra.Command{
	Use:   "remember <chat-id>",
	Short: "Ask the chat's agent to suggest what to remember from the chat",
	Long: `Send the chat's agent the request "Remember from this chat". The agent reads
the chat and answers with a suggestion; nothing is saved. Read it with
'crewship chat memory proposal' once the agent has answered.

--since-last-save reads only what was said since the last save from this
chat; without it the agent reads the whole chat.

Examples:
  crewship chat memory remember c_abc123
  crewship chat memory remember c_abc123 --since-last-save`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}
		sent := chatMemoryRememberSent{ChatID: chatID, Scope: "all"}
		review := map[string]any{"scope": "all"}
		if since, _ := cmd.Flags().GetBool("since-last-save"); since {
			var list chatMemorySaveList
			if err := getJSON(client, chatMemorySavesPath(agentID, chatID), &list); err != nil {
				return err
			}
			if list.LastSavedAt == nil || *list.LastSavedAt == "" {
				return fmt.Errorf("nothing was saved from chat %s yet; ask about the whole chat without --since-last-save", chatID)
			}
			sent.Scope, sent.Since = "since", *list.LastSavedAt
			review = map[string]any{"scope": "since", "since": *list.LastSavedAt}
		}
		wsToken, err := cli.WSTokenFromServer(client)
		if err != nil {
			return fmt.Errorf("get WS token: %w", err)
		}
		ws, err := cli.NewWSClient(streamServerURL(), wsToken)
		if err != nil {
			return err
		}
		defer ws.Close()
		if err := ws.Subscribe("session:" + chatID); err != nil {
			return fmt.Errorf("subscribe: %w", err)
		}
		if err := ws.SendMessageWithMetadata("agent:"+agentID, chatID, chatMemoryReviewText, 0, map[string]any{"memory_review": review}); err != nil {
			return fmt.Errorf("send: %w", err)
		}
		timeout, _ := cmd.Flags().GetDuration("timeout")
		confirmed, err := awaitChatEventAccepted(ws, chatID, timeout)
		if err != nil {
			return err
		}
		sent.Confirmed = confirmed
		return resolvedFormatter(cmd).AutoHuman(sent, func() {
			if confirmed {
				cli.PrintSuccess("Asked the agent what to remember. Read the suggestion with 'crewship chat memory proposal " + chatID + "' when it has answered.")
			} else {
				fmt.Println("Sent; the server has not confirmed yet. Check 'crewship chat memory proposal " + chatID + "' in a moment.")
			}
		})
	},
}

// awaitChatEventAccepted waits for the chat's first event after a send: an
// error event (or a close frame) refuses the request, any other event means
// the server took it. false without an error: nothing came within timeout.
func awaitChatEventAccepted(src chatEventSource, chatID string, timeout time.Duration) (bool, error) {
	type read struct {
		msg *cli.WSMessage
		err error
	}
	reads := make(chan read, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			msg, err := src.ReadMessage()
			select {
			case reads <- read{msg, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	channel := "session:" + chatID
	for {
		select {
		case <-deadline.C:
			return false, nil
		case r := <-reads:
			if r.err != nil {
				return false, fmt.Errorf("ws read: %w", r.err)
			}
			if reason, ok := cli.CloseReason(r.msg); ok {
				if r.msg.Channel == "" || r.msg.Channel == channel {
					return false, fmt.Errorf("server refused the request: %s", reason)
				}
				continue
			}
			if r.msg.Type != "chat_event" || (r.msg.Channel != "" && r.msg.Channel != channel) {
				continue
			}
			var ev cli.ChatEventPayload
			if json.Unmarshal(r.msg.Payload, &ev) != nil {
				continue
			}
			if ev.Type == "error" {
				return false, fmt.Errorf("server refused the request: %s", ev.Content)
			}
			return true, nil
		}
	}
}

var chatMemoryProposalCmd = &cobra.Command{
	Use:   "proposal <chat-id>",
	Short: "Show the agent's newest suggestion of what to remember, numbered for 'save'",
	Long: `Show the suggestion the agent made in the chat (the newest, or the one named
by --proposal), one numbered line each with where it would be saved. Lines
that look like a secret are marked and are never saved.

Examples:
  crewship chat memory proposal c_abc123
  crewship chat memory proposal c_abc123 --proposal mp_0123abcd --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		all, err := chatMemoryProposals(client, chatID)
		if err != nil {
			return err
		}
		id, _ := cmd.Flags().GetString("proposal")
		prop, err := pickMemoryProposal(all, chatID, id)
		if err != nil {
			return err
		}
		if prop.Items == nil {
			prop.Items = []chatMemoryProposalItem{}
		}
		return resolvedFormatter(cmd).AutoHuman(prop, func() {
			if len(prop.Items) == 0 {
				fmt.Println("Nothing new to remember from this chat.")
				return
			}
			// The lines are the agent's words: they reach the terminal
			// without control characters.
			fmt.Printf("Suggestion %s:\n", sanitizeTerminal(prop.ProposalID))
			for i, item := range prop.Items {
				text := sanitizeTerminal(item.Text)
				if item.Secret {
					text = "(looks like a secret; never saved)"
				}
				fmt.Printf("  %d. [%s] %s\n", i+1, sanitizeTerminal(item.Destination), text)
			}
		})
	},
}

var chatMemorySavesCmd = &cobra.Command{
	Use:   "saves <chat-id>",
	Short: "List what was saved to memory from the chat, newest first",
	Example: `  crewship chat memory saves c_abc123
  crewship chat memory saves c_abc123 --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}
		var list chatMemorySaveList
		if err := getJSON(client, chatMemorySavesPath(agentID, chatID), &list); err != nil {
			return err
		}
		if list.Saves == nil {
			list.Saves = []chatMemorySave{}
		}
		return resolvedFormatter(cmd).AutoHuman(list, func() {
			if len(list.Saves) == 0 {
				fmt.Printf("Nothing was saved to memory from chat %s.\n", chatID)
				return
			}
			rows := make([][]string, 0, len(list.Saves))
			for _, s := range list.Saves {
				when := s.SavedAt
				if s.State == "undone" && s.UndoneAt != "" {
					when = s.UndoneAt
				}
				rows = append(rows, []string{sanitizeTerminal(s.ID), sanitizeTerminal(s.State), sanitizeTerminal(describeChatMemorySave(s)), sanitizeTerminal(orDash(when))})
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "SAVE\tSTATE\tWHAT\tWHEN")
			for _, row := range rows {
				fmt.Fprintln(tw, strings.Join(row, "\t"))
			}
			_ = tw.Flush()
		})
	},
}

var chatMemorySaveCmd = &cobra.Command{
	Use:   "save <chat-id>",
	Short: "Save the agent's suggestion to memory: all lines or a chosen few, edited or moved",
	Long: `Save the agent's suggestion (the newest, or --proposal) the way the card's
Save button does. Every line goes where the agent suggested unless --to
moves it: agent (the agent's memory), you (your own notes, About you) or
crew (the crew's memory). --only keeps the numbered lines from 'proposal';
--edit replaces a line's text. Lines that look like a secret are never
saved. Retrying the same save writes nothing twice; after an Undo the
next save writes again.

Examples:
  crewship chat memory save c_abc123
  crewship chat memory save c_abc123 --only 1,3 --to 3=crew
  crewship chat memory save c_abc123 --edit 1="Reports go out on Mondays at 8:00."`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}
		all, err := chatMemoryProposals(client, chatID)
		if err != nil {
			return err
		}
		id, _ := cmd.Flags().GetString("proposal")
		prop, err := pickMemoryProposal(all, chatID, id)
		if err != nil {
			return err
		}
		only, _ := cmd.Flags().GetString("only")
		to, _ := cmd.Flags().GetStringArray("to")
		edit, _ := cmd.Flags().GetStringArray("edit")
		lines, err := chatMemoryLinesToSave(prop.Items, only, to, edit)
		if err != nil {
			return err
		}
		path := chatMemorySavesPath(agentID, chatID)
		var list chatMemorySaveList
		if err := getJSON(client, path, &list); err != nil {
			return err
		}
		attempt := 0
		for _, s := range list.Saves {
			if chatMemoryIsSaveOf(s.OperationID, prop.ProposalID) {
				if s.State == "saved" {
					return fmt.Errorf("suggestion %s is already saved as %s; undo it first with 'crewship chat memory undo %s %s'", prop.ProposalID, s.ID, chatID, s.ID)
				}
				attempt++
			}
		}
		var saved chatMemorySave
		body := map[string]any{"operation_id": chatMemorySaveOperationID(prop.ProposalID, attempt), "items": lines}
		if err := postJSON(client, path, body, &saved); err != nil {
			return err
		}
		if saved.State != "saved" {
			return fmt.Errorf("the server did not save it (state %q); try again", saved.State)
		}
		return resolvedFormatter(cmd).AutoHuman(saved, func() {
			id := sanitizeTerminal(saved.ID)
			fmt.Printf("Saved %s (save %s). Undo with 'crewship chat memory undo %s %s'.\n", sanitizeTerminal(describeChatMemorySave(saved)), id, sanitizeTerminal(chatID), id)
		})
	},
}

var chatMemoryUndoCmd = &cobra.Command{
	Use:   "undo <chat-id> <save-id>",
	Short: "Take one save from the chat back out of memory",
	Long: `Remove exactly the lines one save added, wherever they went. A line that was
already in memory before the save stays. Undoing twice is harmless.

Examples:
  crewship chat memory undo c_abc123 cms_0123abcd`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID, saveID := args[0], args[1]
		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}
		resp, err := client.Delete(chatMemorySavesPath(agentID, chatID) + "/" + url.PathEscape(saveID))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var undone chatMemorySave
		if err := cli.ReadJSON(resp, &undone); err != nil {
			return err
		}
		return resolvedFormatter(cmd).AutoHuman(undone, func() {
			fmt.Println("Undone · nothing from save " + sanitizeTerminal(undone.ID) + " is in memory.")
		})
	},
}

func init() {
	for _, c := range []*cobra.Command{chatMemoryRememberCmd, chatMemorySavesCmd, chatMemorySaveCmd, chatMemoryUndoCmd} {
		c.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	}
	chatMemoryRememberCmd.Flags().Bool("since-last-save", false, "Read only what was said since the last save from this chat")
	chatMemoryRememberCmd.Flags().Duration("timeout", chatQueueDefaultWait, "How long to wait for the server to take the request")
	chatMemoryProposalCmd.Flags().String("proposal", "", "The suggestion id (mp_…); default: the newest")
	chatMemorySaveCmd.Flags().String("proposal", "", "The suggestion id (mp_…); default: the newest")
	chatMemorySaveCmd.Flags().String("only", "", "Save only these line numbers, comma-separated (from 'proposal')")
	chatMemorySaveCmd.Flags().StringArray("to", nil, "Move a line: LINE=agent|you|crew (repeatable)")
	chatMemorySaveCmd.Flags().StringArray("edit", nil, "Replace a line's text: LINE=TEXT (repeatable)")
	chatMemoryCmd.AddCommand(chatMemoryRememberCmd, chatMemoryProposalCmd, chatMemorySavesCmd, chatMemorySaveCmd, chatMemoryUndoCmd)
	chatCmd.AddCommand(chatMemoryCmd)
}
