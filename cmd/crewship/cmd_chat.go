package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chatkind"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// chatCmd shows the full message log for a chat. Useful when you want
// to read what an agent answered without scrolling the live stream — or
// for archival / sharing of past conversations.
//
// Output is a sequence of "role · timestamp" headers followed by message
// bodies, optionally piped through the streaming markdown renderer so
// the on-disk markdown of past responses lands as styled output. JSON
// path returns the raw message list for scripting.
var chatCmd = &cobra.Command{
	Use:   "chat <chat-id>",
	Short: "Manage agent sessions and shared chat rooms",
	Long: `Print every message in a chat session — user prompts, assistant
responses, tool calls — as a rendered markdown transcript.

Use 'chat room' for direct messages, private groups and workspace channels
with people and explicitly mentioned agents.

Examples:
  crewship chat c_abc123
  crewship chat c_abc123 --no-markdown    # plain text
  crewship chat c_abc123 --format json | jq '.[] | {role, content}'
  crewship chat c_abc123 --since 24h      # filter by time (client-side)
  crewship chat c_abc123 --parts          # thinking and tool calls too
  crewship chat export c_abc123 -o chat.md
  crewship chat room list
  crewship chat room direct <user-id>`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]

		path := "/api/v1/chats/" + url.PathEscape(chatID) + "/messages?limit=500"
		var body struct {
			Messages []map[string]any `json:"messages" yaml:"messages"`
		}
		if err := getJSON(client, path, &body); err != nil {
			return err
		}

		// Apply optional --since filter client-side. Server has no since
		// param on this endpoint and adding it server-side is out of scope
		// for the CLI — filtering N≤500 entries in Go is cheap.
		if since, _ := cmd.Flags().GetString("since"); since != "" {
			t, err := parseSince(since)
			if err != nil {
				return fmt.Errorf("bad --since: %w", err)
			}
			filtered := body.Messages[:0]
			for _, m := range body.Messages {
				if mt, ok := chatMessageTime(m); !ok || mt.After(t) {
					filtered = append(filtered, m)
				}
			}
			body.Messages = filtered
		}

		jq, _ := cmd.Flags().GetString("filter")
		if jq != "" {
			return emitJSONFiltered(cmd, body.Messages)
		}
		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(body.Messages)
		case "yaml":
			return f.YAML(body.Messages)
		}

		// Pretty path: use markdown renderer for assistant messages, plain
		// for everything else, with role/timestamp headers.
		md := resolveMarkdownFromCmd(cmd)
		withParts, _ := cmd.Flags().GetBool("parts")
		printChatTranscriptParts(body.Messages, md, withParts)
		return nil
	},
}

// chatMessageTime reads a transcript message's timestamp. The wire field is
// `ts` (conversation.Message.Timestamp, RFC 3339 with nanoseconds); this
// command used to read `created_at`, which the messages endpoint never sends,
// so --since filtered nothing and every header printed without a time.
// `created_at` stays as a fallback only for hand-built fixtures and exports.
func chatMessageTime(m map[string]any) (time.Time, bool) {
	for _, key := range []string{"ts", "created_at"} {
		if raw, ok := m[key].(string); ok && raw != "" {
			t, err := time.Parse(time.RFC3339Nano, raw)
			return t, err == nil
		}
	}
	return time.Time{}, false
}

// printChatTranscript renders messages with role-aware styling. Assistant
// messages go through the markdown renderer; user/system stay plain.
func printChatTranscript(messages []map[string]any, md *cli.MarkdownRenderer) {
	printChatTranscriptParts(messages, md, false)
}

// printChatTranscriptParts is printChatTranscript with --parts: each message's
// thinking, tool calls, tool results and images instead of its flattened text.
// A group chat's user line names its author either way.
func printChatTranscriptParts(messages []map[string]any, md *cli.MarkdownRenderer, withParts bool) {
	if len(messages) == 0 {
		fmt.Printf("%sNo messages.%s\n", cli.Dim, cli.Reset)
		return
	}
	for i, m := range messages {
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		ts := ""
		if t, ok := chatMessageTime(m); ok {
			ts = t.Format("2006-01-02 15:04:05")
		}
		if i > 0 {
			fmt.Println()
		}

		color := cli.Cyan
		switch strings.ToLower(role) {
		case "user", "human":
			color = cli.Yellow
		case "assistant", "model":
			color = cli.Green
		case "system":
			color = cli.Dim
		}
		who := role
		if author, _ := m["author_user_id"].(string); author != "" {
			who = role + " (" + sanitizeTerminal(author) + ")"
		}
		fmt.Printf("%s═══ %s%s%s · %s %s═══%s\n",
			color, cli.Bold, who, cli.Reset+color, ts, color, cli.Reset)

		if withParts {
			printChatParts(m, md, role == "assistant" || role == "model")
			continue
		}
		out := content
		if md != nil && (role == "assistant" || role == "model") {
			out = md.Render(content)
		}
		fmt.Print(out)
		if !strings.HasSuffix(out, "\n") {
			fmt.Println()
		}
		// A failed run keeps the CLI's own words as the content and puts
		// Crewship's explanation (which credential, what to run) in an error
		// part; the flattened view would otherwise drop the explanation.
		for _, e := range chatErrorParts(m, content) {
			fmt.Printf("%sError:%s %s\n", cli.Red, cli.Reset, sanitizeTerminal(e))
		}
	}
}

// chatErrorParts returns the text of a message's error parts, skipping one
// that only repeats its content.
func chatErrorParts(m map[string]any, content string) []string {
	parts, _ := m["parts"].([]any)
	var out []string
	for _, p := range parts {
		part, _ := p.(map[string]any)
		if t, _ := part["type"].(string); t != "error" {
			continue
		}
		text, _ := part["content"].(string)
		if text = strings.TrimSpace(text); text != "" && text != strings.TrimSpace(content) {
			out = append(out, text)
		}
	}
	return out
}

// chatReactCmd groups the three reaction subcommands. Wraps
// MessageReactionsHandler on the server, scoped by (chat, message, emoji,
// user) — emoji presence is idempotent server-side, so add/remove can be
// called blindly without first checking list.
var chatReactCmd = &cobra.Command{
	Use:   "react",
	Short: "Add, remove or list emoji reactions on a chat message",
}

var chatReactAddCmd = &cobra.Command{
	Use:   "add <chat-id> <message-id> <emoji>",
	Short: "Add an emoji reaction to a message",
	Args:  cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		body := map[string]string{"emoji": args[2]}
		path := "/api/v1/chats/" + url.PathEscape(args[0]) +
			"/messages/" + url.PathEscape(args[1]) + "/reactions"
		if err := postJSON(client, path, body, nil); err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Added %s to message %s.", args[2], args[1]))
		return nil
	},
}

var chatReactRemoveCmd = &cobra.Command{
	Use:     "remove <chat-id> <message-id> <emoji>",
	Aliases: []string{"rm", "delete"},
	Short:   "Remove your emoji reaction from a message",
	Args:    cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		path := "/api/v1/chats/" + url.PathEscape(args[0]) +
			"/messages/" + url.PathEscape(args[1]) +
			"/reactions/" + url.PathEscape(args[2])
		if err := deleteJSON(client, path); err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Removed %s from message %s.", args[2], args[1]))
		return nil
	},
}

var chatReactListCmd = &cobra.Command{
	Use:   "list <chat-id> <message-id>",
	Short: "List emoji reactions on a message (with counts)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		path := "/api/v1/chats/" + url.PathEscape(args[0]) +
			"/messages/" + url.PathEscape(args[1]) + "/reactions"
		var body struct {
			Reactions []struct {
				Emoji string `json:"emoji" yaml:"emoji"`
				Count int    `json:"count" yaml:"count"`
				Mine  bool   `json:"mine" yaml:"mine"`
			} `json:"reactions" yaml:"reactions"`
		}
		if err := getJSON(client, path, &body); err != nil {
			return err
		}

		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(body.Reactions)
		case "yaml":
			return f.YAML(body.Reactions)
		}

		if len(body.Reactions) == 0 {
			fmt.Printf("%sNo reactions.%s\n", cli.Dim, cli.Reset)
			return nil
		}
		headers := []string{"EMOJI", "COUNT", "MINE"}
		var rows [][]string
		for _, r := range body.Reactions {
			mine := "no"
			if r.Mine {
				mine = "yes"
			}
			rows = append(rows, []string{r.Emoji, fmt.Sprintf("%d", r.Count), mine})
		}
		f.Table(headers, rows)
		return nil
	},
}

// chatSteerCmd delivers a mid-turn steering message into a chat session.
// The server guards against racing a second run into a live turn — today
// the message is QUEUED for the next turn (live injection is a follow-up).
// This is the CLI parity for POST /api/v1/chats/{chatId}/steer.
var chatSteerCmd = &cobra.Command{
	Use:   "steer <chat-id>",
	Short: "Send a mid-turn steering message into a chat (queued for the next turn)",
	Long: `Queue a steering message for a chat session. If the agent is mid-turn,
the message is held and applied on the next turn rather than interrupting the
running one (live mid-turn injection is a planned follow-up). The text is
scanned for prompt-injection before it is accepted.

Examples:
  crewship chat steer c_abc123 --message "focus on the auth bug first"
  crewship chat steer c_abc123 -m "use the staging DB, not prod"`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		message, _ := cmd.Flags().GetString("message")
		if strings.TrimSpace(message) == "" {
			return fmt.Errorf("--message is required")
		}
		chatID := args[0]

		path := "/api/v1/chats/" + url.PathEscape(chatID) + "/steer"
		var res struct {
			Queued   bool `json:"queued" yaml:"queued"`
			InFlight bool `json:"in_flight" yaml:"in_flight"`
		}
		if err := postJSON(client, path, map[string]string{"message": message}, &res); err != nil {
			return err
		}

		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(res)
		case "yaml":
			return f.YAML(res)
		}
		if res.InFlight {
			cli.PrintSuccess("Steering message queued — a run is in flight; it will apply on the next turn.")
		} else {
			cli.PrintSuccess("Steering message queued for the next turn.")
		}
		return nil
	},
}

// chatAttachCmd uploads a file as an attachment scoped to a (agent, chat)
// pair. The server route lives under /agents/{agentId}/chats/{chatId}, so
// the CLI resolves the agent ID from the chat (which the local server can
// answer via the messages-prefetch trick — see lookupChatAgentID below).
var chatAttachCmd = &cobra.Command{
	Use:   "attach <chat-id> <file-path>",
	Short: "Upload a file as an attachment to a chat session",
	Long: `Attach a file to a chat session. The file lands under
/output/<agent-slug>/attachments/<chat-id>/ inside the agent container — the
agent can read it like any other file in its workspace.

The agent ID is auto-resolved from the chat: pass --agent <slug-or-id> to
override (useful when the lookup is ambiguous or you've pre-fetched it).

Examples:
  crewship chat attach c_abc123 ./diagram.png
  crewship chat attach c_abc123 ./logs.tar.gz --agent viktor`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		localPath := args[1]

		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}

		result, err := uploadChatAttachment(cmd.Context(), client, agentID, chatID, localPath)
		if err != nil {
			return err
		}
		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(result)
		}
		if f.Format == "quiet" {
			_, err := fmt.Fprintln(f.Writer, result.Path)
			return err
		}
		if result.AgentPath != "" {
			cli.PrintSuccess(fmt.Sprintf("Uploaded %s (%d bytes) → %s",
				result.Filename, result.Size, result.AgentPath))
		} else {
			cli.PrintSuccess(fmt.Sprintf("Uploaded %s to chat %s.",
				filepath.Base(localPath), chatID))
		}
		return nil
	},
}

// chatAttachmentsCmd groups the two lifecycle halves of a chat attachment that
// `chat attach` (the upload) never had: enumerating them and removing them.
//
// Until these existed a chat attachment could be created and then neither
// listed nor deleted through any API. That was not merely missing convenience:
// chat blobs are deliberately not content-addressed — the path is the
// agent-visible contract — so they sit outside the reclaim sweep, and without a
// delete the only way to recover the bytes was to delete the whole chat.
//
// Both resolve the agent from the chat exactly as `chat attach` does; pass
// --agent to skip the scan.
var chatAttachmentsCmd = &cobra.Command{
	Use:     "attachments",
	Aliases: []string{"attachment"},
	Short:   "List or remove the files attached to a chat session",
}

var chatAttachmentsListCmd = &cobra.Command{
	Use:   "list <chat-id>",
	Short: "List the files attached to a chat session",
	Long: `Show every file attached to a chat session: its id, name, size,
checksum and the path the agent reads it from.

The ID column is the attachment's durable identity — the same upload always
resolves to the same id and the same bytes, and it is what 'chat attachments
delete' takes.

Examples:
  crewship chat attachments list c_abc123
  crewship chat attachments list c_abc123 --format json | jq '.[].agent_path'`,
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

		resp, err := client.Get("/api/v1/agents/" + url.PathEscape(agentID) +
			"/chats/" + url.PathEscape(chatID) + "/attachments")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var items []struct {
			ID        string `json:"id" yaml:"id"`
			Filename  string `json:"filename" yaml:"filename"`
			SizeBytes int64  `json:"size_bytes" yaml:"size_bytes"`
			SHA256    string `json:"sha256" yaml:"sha256"`
			Path      string `json:"path" yaml:"path"`
			AgentPath string `json:"agent_path" yaml:"agent_path"`
			CreatedAt string `json:"created_at" yaml:"created_at"`
		}
		if err := cli.ReadJSON(resp, &items); err != nil {
			return err
		}

		f := newFormatter()
		headers := []string{"ID", "FILENAME", "SIZE", "SHA256", "AGENT PATH", "CREATED"}
		var rows [][]string
		for _, it := range items {
			created := it.CreatedAt
			if t, err := time.Parse(time.RFC3339, created); err == nil {
				created = t.Format("2006-01-02 15:04")
			}
			// Twelve hex characters is enough to recognise a file across two
			// uploads of one name; the full digest is in --format json.
			short := it.SHA256
			if len(short) > 12 {
				short = short[:12]
			}
			rows = append(rows, []string{
				it.ID, it.Filename, fmt.Sprintf("%d", it.SizeBytes),
				short, it.AgentPath, created,
			})
		}
		return f.Auto(items, headers, rows)
	},
}

var chatAttachmentsDeleteCmd = &cobra.Command{
	Use:     "delete <chat-id> <attachment-id>",
	Aliases: []string{"rm", "remove"},
	Short:   "Remove one file from a chat session (deletes the bytes too)",
	Long: `Delete a chat attachment: the metadata row and the stored file.

Idempotent — deleting an attachment that is already gone succeeds, because
what the caller asked for is already true. Get the attachment id from
'crewship chat attachments list'.

Examples:
  crewship chat attachments delete c_abc123 att_xyz789 --yes
  crewship chat attachments rm c_abc123 att_xyz789 --agent atlas --yes`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID, attachmentID := args[0], args[1]

		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			if !confirmInteractive(fmt.Sprintf("Delete attachment %s from chat %s? The file is removed too.",
				attachmentID, chatID)) {
				return fmt.Errorf("aborted")
			}
		}

		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}

		resp, err := client.Delete("/api/v1/agents/" + url.PathEscape(agentID) +
			"/chats/" + url.PathEscape(chatID) + "/attachments/" + url.PathEscape(attachmentID))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		out := map[string]string{"chat_id": chatID, "attachment_id": attachmentID, "status": "deleted"}
		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(out)
		case "yaml":
			return f.YAML(out)
		}
		cli.PrintSuccess(fmt.Sprintf("Attachment %s removed from chat %s.", attachmentID, chatID))
		return nil
	},
}

// resolveChatAgent is the --agent-or-lookup step every chat subcommand under
// an /agents/{agentId}/chats/{chatId} route repeats. Factored out when the
// attachment lifecycle commands became the fifth and sixth copy.
func resolveChatAgent(cmd *cobra.Command, client *cli.Client, chatID string) (string, error) {
	if override, _ := cmd.Flags().GetString("agent"); override != "" {
		return resolveAgentID(client, override)
	}
	agentID, err := lookupChatAgentID(client, chatID)
	if err != nil {
		return "", fmt.Errorf("resolve agent for chat %s: %w (pass --agent to override)", chatID, err)
	}
	return agentID, nil
}

// chatListCmd lists recent chats for an agent. Same data as the
// SessionsSidebar in the web UI — exposed here so CLI users can pipe
// chat IDs into other commands (e.g. `crewship chat <id>` to print a
// transcript).
var chatListKind string

// chatListSource is the provenance a chat's work came from — the routine
// or the issue that minted it — as GET /agents/{id}/chats?source=1
// attaches it per row. Mirrors internal/api's chatWorkSource wire shape
// field for field (omitempty fields included), so --format json re-emits
// exactly what the server sent instead of a reshaped guess.
type chatListSource struct {
	Kind   string `json:"kind" yaml:"kind"`
	ID     string `json:"id" yaml:"id"`
	Name   string `json:"name" yaml:"name"`
	Slug   string `json:"slug,omitempty" yaml:"slug,omitempty"`
	RunID  string `json:"run_id,omitempty" yaml:"run_id,omitempty"`
	StepID string `json:"step_id,omitempty" yaml:"step_id,omitempty"`
}

var chatListCmd = &cobra.Command{
	Use:   "list <agent-slug-or-id>",
	Short: "List recent chats for an agent (most recent first)",
	Long: `List an agent's recent chats, most recent first.

An agent's chats are not all the same thing. Four writers land in the same
list — a person opening a conversation, a routine minting one chat PER STEP,
an issue starting work, and one agent delegating to another — and on a busy
agent the routine rows outnumber the rest by an order of magnitude. --kind
narrows to the ones you meant:

  direct    a person talking to this agent (the ones you opened)
  routine   routine steps, cron dispatches, webhook triggers
  issue     the chat an issue runs its work in
  agent     agent-to-agent delegation

Comma-separate to combine, e.g. --kind direct,issue. Omitted, every kind is
listed — the filter narrows, it never reorders.

Three more server-side filters narrow the same page: --search matches chat
titles (case-insensitive), --chat pins the list to one chat id, and --routine
keeps only the chats a given routine id minted.

--with-source asks the server to attach each row's provenance — which
routine (and step, and run) or which issue the chat works for. The table
gains a SOURCE column; --output json gains a "source" object per row.

  crewship chat list casey --kind direct
  crewship chat list casey --kind routine --output json
  crewship chat list casey --search rollback
  crewship chat list casey --routine pipe_abc123 --with-source
  crewship chat list casey --counts          # + per-kind totals (sidebar tabs)
  crewship chat list casey --states          # + STATE: what each chat waits on

--states adds the live state the web chat list shows under each title: a
STATE column (running, needs approval, needs answer, held: no credential,
held: budget reached, interrupted) and, in --output json, the fields
running, pending_ask, pending_approval, held and interrupted_at.

--counts asks for the per-kind totals the sidebar's tabs show. They describe
every chat of the agent you may see, not just this page, and print under the
table; --output json wraps the page as {"chats": [...], "kind_counts": {...}}.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}

		var chats []struct {
			ID             string          `json:"id" yaml:"id"`
			Title          *string         `json:"title" yaml:"title"`
			Status         string          `json:"status" yaml:"status"`
			MessageCount   int             `json:"message_count" yaml:"message_count"`
			StartedAt      string          `json:"started_at" yaml:"started_at"`
			CreatedAt      string          `json:"created_at" yaml:"created_at"`
			EndedAt        *string         `json:"ended_at" yaml:"ended_at"`
			Origin         *string         `json:"origin" yaml:"origin"`
			LastActivityAt string          `json:"last_activity_at" yaml:"last_activity_at"`
			UnreadCount    int             `json:"unread_count" yaml:"unread_count"`
			Kind           string          `json:"kind" yaml:"kind"`
			Source         *chatListSource `json:"source,omitempty" yaml:"source,omitempty"`
			// --states only (chat v5 list): absent means the server did not
			// say, never "no", so they stay pointers and omitempty.
			PendingAsk      *bool   `json:"pending_ask,omitempty" yaml:"pending_ask,omitempty"`
			PendingApproval *bool   `json:"pending_approval,omitempty" yaml:"pending_approval,omitempty"`
			Running         *bool   `json:"running,omitempty" yaml:"running,omitempty"`
			InterruptedAt   *string `json:"interrupted_at,omitempty" yaml:"interrupted_at,omitempty"`
			Held            *string `json:"held,omitempty" yaml:"held,omitempty"`
		}
		path := "/api/v1/agents/" + agentID + "/chats"
		// Sent only when asked. An empty `kind` and an absent one mean the
		// same thing to the server, but sending one anyway would put this
		// command's default behaviour at the mercy of the parameter's
		// parsing rather than of the server's default. Same for the page:
		// the server's page is the default page (list_paging.go).
		q := url.Values{}
		if k := strings.TrimSpace(chatListKind); k != "" {
			q.Set("kind", k)
		}
		if search, _ := cmd.Flags().GetString("search"); strings.TrimSpace(search) != "" {
			q.Set("q", strings.TrimSpace(search))
		}
		if chatID, _ := cmd.Flags().GetString("chat"); chatID != "" {
			q.Set("chat_id", chatID)
		}
		if routineID, _ := cmd.Flags().GetString("routine"); routineID != "" {
			q.Set("routine_id", routineID)
		}
		// `source` is the literal "1" on purpose: the server compares the
		// query value against exactly that string, so a bool-flag-rendered
		// "true" would silently ask for nothing.
		if withSource, _ := cmd.Flags().GetBool("with-source"); withSource {
			q.Set("source", "1")
		}
		// Same literal-"1" rule as source: the server compares against it.
		withCounts, _ := cmd.Flags().GetBool("counts")
		if withCounts {
			q.Set("counts", "1")
		}
		// Same literal-"1" rule again.
		withStates, _ := cmd.Flags().GetBool("states")
		if withStates {
			q.Set("states", "1")
		}
		limit, _ := cmd.Flags().GetInt("limit")
		offset, _ := cmd.Flags().GetInt("offset")
		setListPaging(q, limit, offset)
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		meta := readListMeta(resp)
		kindCounts := parseChatKindCounts(resp.Header.Get(chatkind.CountsHeader))
		if err := cli.ReadJSON(resp, &chats); err != nil {
			return err
		}

		f := newFormatter()
		// KIND, not ORIGIN, and it replaces rather than joins it: origin is
		// the raw provenance token (six values, three of which a reader has
		// to know mean "a machine did this"), kind is the answer to the
		// question the column was being read for. `--output json` still
		// carries both.
		//
		// SOURCE names the specific routine or issue behind a kind=routine /
		// kind=issue row (it needs --with-source to be filled in — the
		// server computes it only on request), because "150 routine chats"
		// becomes navigable the moment the column says WHICH routine.
		headers := []string{"ID", "TITLE", "KIND", "SOURCE", "STATUS", "MSGS", "UNREAD", "LAST ACTIVITY"}
		if withStates {
			headers = append(headers, "STATE")
		}
		var rows [][]string
		for _, c := range chats {
			title := "-"
			if c.Title != nil && *c.Title != "" {
				title = truncateString(*c.Title, 36)
			}
			kind := c.Kind
			if kind == "" {
				// A server older than the kind field. Say so rather than
				// printing an empty cell that reads as "no kind".
				kind = "-"
			}
			source := "-"
			if c.Source != nil {
				source = c.Source.Name
				if source == "" {
					source = c.Source.Slug
				}
				if source == "" {
					source = c.Source.ID
				}
				source = truncateString(source, 24)
			}
			// Server orders by last activity and falls back to started_at
			// when a legacy row predates the column.
			activity := c.LastActivityAt
			if activity == "" {
				activity = c.StartedAt
			}
			if t, err := time.Parse(time.RFC3339, activity); err == nil {
				activity = t.Format("2006-01-02 15:04")
			}
			unread := "-"
			if c.UnreadCount > 0 {
				unread = fmt.Sprintf("%d", c.UnreadCount)
			}
			row := []string{
				c.ID, title, kind, source, c.Status,
				fmt.Sprintf("%d", c.MessageCount),
				unread, activity,
			}
			if withStates {
				row = append(row, chatLiveStateLabel(c.PendingApproval, c.PendingAsk, c.Running, c.InterruptedAt, c.Held))
			}
			rows = append(rows, row)
		}
		if withCounts && !f.RoutesToHuman() {
			// The totals live in a response header, so a machine format would
			// otherwise drop them; wrap the page instead of changing its shape
			// for callers that did not ask.
			return f.Machine(map[string]any{"chats": chats, "kind_counts": kindCounts})
		}
		if err := f.Auto(chats, headers, rows); err != nil {
			return err
		}
		printListFooter(f, meta, len(chats))
		if withCounts && f.Format != "quiet" {
			fmt.Printf("%s%s%s\n", cli.Dim, formatChatKindCountsLine(kindCounts), cli.Reset)
		}
		return nil
	},
}

// chatReadCmd marks a chat session as read for the calling user — CLI
// parity for PUT /api/v1/agents/{agentId}/chats/{chatId}/read. Clears the
// UNREAD column in `crewship chat list` and the paired "agent replied"
// inbox notification. The agent is auto-resolved from the chat (same
// lookup as `chat attach`); pass --agent to skip the scan.
var chatReadCmd = &cobra.Command{
	Use:   "read <chat-id>",
	Short: "Mark a chat session as read (clears its unread badge and inbox notification)",
	Long: `Advance your read cursor on a chat session to now. The session's unread
count drops to zero and any "agent replied" inbox notification for it is
marked read.

Examples:
  crewship chat read c_abc123
  crewship chat read c_abc123 --agent atlas`,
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

		path := "/api/v1/agents/" + url.PathEscape(agentID) +
			"/chats/" + url.PathEscape(chatID) + "/read"
		var res struct {
			ChatID     string `json:"chat_id" yaml:"chat_id"`
			LastReadAt string `json:"last_read_at" yaml:"last_read_at"`
		}
		if err := putJSON(client, path, map[string]string{}, &res); err != nil {
			return err
		}

		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(res)
		case "yaml":
			return f.YAML(res)
		}
		cli.PrintSuccess(fmt.Sprintf("Chat %s marked read.", chatID))
		return nil
	},
}

// chatRenameCmd gives a chat session a name — CLI parity for
// PATCH /api/v1/agents/{agentId}/chats/{chatId} (PRD chat-as-a-primary-surface,
// Step 2). `chats.title` has existed since the first migration and nothing
// wrote it, so every session in `crewship chat list` reads "-" forever.
//
// The title is normalised server-side (one line, control characters stripped,
// capped) — the CLI sends what the user typed and reports what came back, so
// the two never disagree about what was stored. The agent is auto-resolved from
// the chat (same lookup as `chat read`); pass --agent to skip the scan.
//
// Calls client.Patch directly rather than the patchJSON wrapper: the CLI↔route
// contract test (cli_route_contract_test.go) only sees call sites shaped as a
// method on *cli.Client, so the wrapper form would silently drop this command
// out of the invariant that its route exists.
var chatRenameCmd = &cobra.Command{
	Use:     "rename <chat-id> <title>",
	Aliases: []string{"title"},
	Short:   "Rename a chat session",
	Long: `Set the title of a chat session — what the sidebar, the session list
and the "agent replied" notification call it.

Quote the title: it is one argument, not the rest of the line.

Examples:
  crewship chat rename c_abc123 "Refactor the queue worker"
  crewship chat rename c_abc123 "Audit pass" --agent atlas
  crewship chat rename c_abc123 "Audit pass" --format json`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		title := args[1]

		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}

		resp, err := client.Patch("/api/v1/agents/"+url.PathEscape(agentID)+
			"/chats/"+url.PathEscape(chatID), map[string]string{"title": title})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		// The response is one chat row in the same shape `chat list` prints, so
		// --format json round-trips into the same jq expressions.
		var updated struct {
			ID    string  `json:"id" yaml:"id"`
			Title *string `json:"title" yaml:"title"`
		}
		if err := cli.ReadJSON(resp, &updated); err != nil {
			return err
		}

		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(updated)
		case "yaml":
			return f.YAML(updated)
		case "ndjson":
			return f.NDJSON(updated)
		}
		stored := title
		if updated.Title != nil {
			stored = *updated.Title
		}
		cli.PrintSuccess(fmt.Sprintf("Chat %s renamed to %q.", chatID, stored))
		return nil
	},
}

// chatDeleteCmd removes a chat session and its conversation history —
// CLI parity for DELETE /api/v1/agents/{agentId}/chats/{chatId} (#998).
// The gate is server-side: the chat's creator, or anyone with agent-edit
// rights, may delete. The agent is auto-resolved from the chat (same
// lookup as `chat read`); pass --agent to skip the scan.
var chatDeleteCmd = &cobra.Command{
	Use:   "delete <chat-id>",
	Short: "Delete a chat session and its message history (irreversible)",
	Long: `Remove a chat session, its messages, and read cursors. Useful for
cleaning up one-shot programmatic sessions (routine iterate creates and
removes its own automatically) or abandoned conversations.

This is irreversible — the transcript is gone. Requires --yes or an
interactive confirmation.

Examples:
  crewship chat delete c_abc123 --yes
  crewship chat delete c_abc123 --agent atlas`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]

		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			if !confirmInteractive(fmt.Sprintf("Delete chat %s and its full message history?", chatID)) {
				return fmt.Errorf("aborted")
			}
		}

		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}

		resp, err := client.Delete("/api/v1/agents/" + url.PathEscape(agentID) +
			"/chats/" + url.PathEscape(chatID))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(map[string]string{"chat_id": chatID, "status": "deleted"})
		case "yaml":
			return f.YAML(map[string]string{"chat_id": chatID, "status": "deleted"})
		}
		cli.PrintSuccess(fmt.Sprintf("Chat %s deleted.", chatID))
		return nil
	},
}

// chatCreateCmd opens an empty chat session on an agent — CLI parity for
// POST /api/v1/agents/{agentId}/chats, the only route in the chat tree that
// had no command of its own (rule #3 in CLAUDE.md).
//
// Every existing caller of that route creates a session as a side effect of
// sending something: `ask`, `run`, `routine iterate`. All of them need a
// provider credential, so on an instance without one there is no way to end up
// with a chat at all — `crewship seed` creates none unless --smoke-test runs a
// real agent. That made the control-plane half of
// scripts/test-harness/test-run-stream.sh unrunnable on a fresh CI instance:
// its tenancy and frame-contract sections both need a chat that genuinely
// EXISTS, and both silently skipped for want of one (#1829).
//
// The session starts empty and ACTIVE. Streaming it answers
// stream.open → stream.end/no_active_run, which is exactly the idle contract.
var chatCreateCmd = &cobra.Command{
	Use:   "create <agent-slug-or-id>",
	Short: "Open an empty chat session on an agent",
	Long: `Create a chat session without sending anything to it.

Useful for scripted setups and test fixtures that need a session id up
front, and for opening a conversation on an instance with no provider
credential — 'ask' and 'run' both create their session on the way to a
model call, so neither can produce one there.

Examples:
  crewship chat create atlas
  crewship chat create atlas --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}

		resp, err := client.Post("/api/v1/agents/"+url.PathEscape(agentID)+"/chats",
			map[string]string{"origin": "CLI"})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var created struct {
			ID string `json:"id" yaml:"id"`
		}
		if err := cli.ReadJSON(resp, &created); err != nil {
			return err
		}
		if created.ID == "" {
			return fmt.Errorf("server accepted the chat but returned no id")
		}

		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(map[string]string{"id": created.ID, "agent_id": agentID})
		case "yaml":
			return f.YAML(map[string]string{"id": created.ID, "agent_id": agentID})
		case "ndjson":
			return f.NDJSON(map[string]string{"id": created.ID, "agent_id": agentID})
		case "quiet":
			fmt.Println(created.ID)
			return nil
		}
		// The id goes to STDOUT even in table mode: `$(crewship chat create x)`
		// is the whole point of the command, and PrintSuccess writes to stderr.
		fmt.Println(created.ID)
		cli.PrintSuccess(fmt.Sprintf("Chat %s created.", created.ID))
		return nil
	},
}

// lookupChatAgentID finds which agent owns a chat. See lookupChatAgent —
// this is the id-only spelling most callers want.
func lookupChatAgentID(client *cli.Client, chatID string) (string, error) {
	id, _, err := lookupChatAgent(client, chatID)
	return id, err
}

// agentChatListLimit mirrors the default AND the ceiling of the handler
// behind GET /api/v1/agents/{agentId}/chats (internal/api/agent_chats.go):
// `limit` narrows the page but cannot raise it past 100, so this is the whole
// window lookupChatAgent can see, and a chat older than an agent's hundredth
// most recent is simply not in it. Naming the number
// in the miss message is the difference between "your chat id is wrong" and
// "that chat has aged out of the only listing that can find its owner".
const agentChatListLimit = 100

// lookupChatAgent finds which agent owns a chat by walking the agents list
// and querying each agent's chat list until the chat ID is found, returning
// both the agent id and its slug. Worst case is 1 + N requests and scales with
// #agents — fine for the typical workspace size (single-digit to low-tens),
// and noticeable on a few dozen.
//
// This walk is the ONLY way to answer "who owns this chat": a chat is
// addressable solely under its agent (GET /api/v1/agents/{agentId}/chats),
// and there is no flat GET /api/v1/chats/{chatId} — `resume` used to call one
// and got a 404 every time (#2086).
//
// TWO WAYS IT RETURNS NOTHING, and they are different errors on purpose:
//
//   - the chat is genuinely not in any list the caller can read → a
//     NotFoundf, so the exit code is ExitNotFound. The message names
//     agentChatListLimit, because a chat that has aged past an agent's
//     hundredth most recent is invisible here while still being perfectly
//     resumable by run-id.
//   - every agent's list failed (403 on each, or a 500) → the first failure,
//     wrapped, NOT a not-found. Zero chats were searched, and reporting that
//     as "chat not found" points the user at their chat id instead of at
//     their permissions.
func lookupChatAgent(client *cli.Client, chatID string) (agentID, agentSlug string, err error) {
	// include_setup=1: a chat can belong to the onboarding Guide, whose crew
	// the default roster hides; a walk that cannot see the owner answers "not
	// found" for a chat that exists.
	resp, err := client.Get("/api/v1/agents?include_setup=1")
	if err != nil {
		return "", "", err
	}
	if err := cli.CheckError(resp); err != nil {
		return "", "", err
	}
	var agents []struct {
		ID   string `json:"id" yaml:"id"`
		Slug string `json:"slug" yaml:"slug"`
	}
	if err := cli.ReadJSON(resp, &agents); err != nil {
		return "", "", err
	}
	if len(agents) == 0 {
		return "", "", cli.NotFoundf("no agents in this workspace, so no chat is addressable here — "+
			"check you are in the workspace that owns chat %s (`crewship workspace current`)", chatID)
	}

	// Count what could not be searched, and keep the first reason. Skipping an
	// unreadable agent is right — one denial must not hide a chat somebody
	// else owns — but discarding the reason is not: when nothing could be read
	// the walk has searched zero chats, and "not found" then blames the user's
	// chat id for what is really a 403 or a 500.
	var unreadable int
	var firstErr error
	for _, a := range agents {
		var chats []struct {
			ID string `json:"id" yaml:"id"`
		}
		if err := getJSON(client, "/api/v1/agents/"+a.ID+"/chats", &chats); err != nil {
			unreadable++
			if firstErr == nil {
				name := a.Slug
				if name == "" {
					name = a.ID
				}
				firstErr = fmt.Errorf("agent %s: %w", name, err)
			}
			continue
		}
		for _, c := range chats {
			if c.ID == chatID {
				return a.ID, a.Slug, nil
			}
		}
	}

	switch {
	case unreadable == len(agents):
		// Nothing was searched. Deliberately NOT NotFoundf: exiting as
		// ExitNotFound would tell a script the chat does not exist when the
		// truth is that the caller cannot see any of the lists that would say.
		return "", "", fmt.Errorf("could not read the chat list of any of the %d agents in this workspace, "+
			"so nothing was searched: %w", len(agents), firstErr)
	case unreadable > 0:
		return "", "", cli.NotFoundf("chat %s not found in the %d most recent chats of the %d agents that could be "+
			"read; %d could not be read (first: %v)",
			chatID, agentChatListLimit, len(agents)-unreadable, unreadable, firstErr)
	default:
		return "", "", cli.NotFoundf("chat %s not found in any agent's %d most recent chats — that listing is "+
			"the only way to find a chat's owner, so an older chat is invisible to it even though it still "+
			"exists; resume it by run-id instead (`crewship resume <run-id>`)", chatID, agentChatListLimit)
	}
}

// postMultipart issues a multipart/form-data POST without going through
// the JSON-encoding client.Post path. Picks up auth + workspace_id the
// same way cli.Client.Do does.
func postMultipart(ctx context.Context, client *cli.Client, path, contentType string, body io.Reader) (*http.Response, error) {
	// Build through client.NewRequest so workspace injection AND the issue
	// #571 token-host guard run here too — setting the bearer by hand would
	// bypass that guard and leak the token to a mismatched server host (CLI1).
	req, err := client.NewRequest(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	// net/http cannot infer the size of a streaming multipart reader.
	// An unknown length makes the server reserve the entire batch budget.
	if form, ok := body.(*chatUploadForm); ok {
		req.ContentLength = form.contentLength
	}
	req.Header.Set("Content-Type", contentType)
	return uploadHTTPClient(client).Do(req)
}

// uploadHTTPClient is the client's HTTP client with room for a large upload
// over a slow link: the server accepts an upload for up to 15 minutes. An
// explicit CREWSHIP_HTTP_TIMEOUT still wins.
func uploadHTTPClient(client *cli.Client) *http.Client {
	c := *client.HTTPClient
	if os.Getenv("CREWSHIP_HTTP_TIMEOUT") == "" && c.Timeout < cliUploadTimeout {
		c.Timeout = cliUploadTimeout
	}
	return &c
}

const cliUploadTimeout = 16 * time.Minute

// chatParticipantsCmd groups the group-chat membership subcommands. CLI
// parity for the /api/v1/chats/{chatId}/participants endpoints. Adding the
// first participant promotes the chat to a group, after which the agent
// responds only when @mentioned.
var chatParticipantsCmd = &cobra.Command{
	Use:     "participants",
	Aliases: []string{"members"},
	Short:   "Manage who is in a multi-user group chat",
}

var chatParticipantsAddCmd = &cobra.Command{
	Use:   "add <chat-id> <user-id>",
	Short: "Add a user to a chat (promotes it to a group chat)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		role, _ := cmd.Flags().GetString("role")
		body := map[string]string{"user_id": args[1]}
		if role != "" {
			body["role"] = role
		}
		path := "/api/v1/chats/" + url.PathEscape(args[0]) + "/participants"
		if err := postJSON(client, path, body, nil); err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Added %s to chat %s (now a group chat).", args[1], args[0]))
		return nil
	},
}

var chatParticipantsRemoveCmd = &cobra.Command{
	Use:     "remove <chat-id> <user-id>",
	Aliases: []string{"rm", "delete"},
	Short:   "Remove a user from a group chat",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		path := "/api/v1/chats/" + url.PathEscape(args[0]) +
			"/participants/" + url.PathEscape(args[1])
		if err := deleteJSON(client, path); err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Removed %s from chat %s.", args[1], args[0]))
		return nil
	},
}

var chatParticipantsListCmd = &cobra.Command{
	Use:   "list <chat-id>",
	Short: "List the participants of a group chat",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		path := "/api/v1/chats/" + url.PathEscape(args[0]) + "/participants"
		var body struct {
			Participants []struct {
				UserID   string `json:"user_id" yaml:"user_id"`
				Email    string `json:"email" yaml:"email"`
				FullName string `json:"full_name" yaml:"full_name"`
				Role     string `json:"role" yaml:"role"`
				JoinedAt string `json:"joined_at" yaml:"joined_at"`
			} `json:"participants" yaml:"participants"`
		}
		if err := getJSON(client, path, &body); err != nil {
			return err
		}
		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(body.Participants)
		case "yaml":
			return f.YAML(body.Participants)
		}
		if len(body.Participants) == 0 {
			fmt.Printf("%sNo participants (private chat).%s\n", cli.Dim, cli.Reset)
			return nil
		}
		headers := []string{"USER ID", "EMAIL", "NAME", "ROLE"}
		var rows [][]string
		for _, p := range body.Participants {
			rows = append(rows, []string{p.UserID, p.Email, p.FullName, p.Role})
		}
		f.Table(headers, rows)
		return nil
	},
}

func init() {
	chatCmd.Flags().String("since", "", "Only show messages newer than this (1h, 24h, RFC3339)")
	chatCmd.Flags().Bool("markdown", false, "Force markdown ANSI styling")
	chatCmd.Flags().Bool("no-markdown", false, "Disable markdown ANSI styling")
	chatCmd.Flags().Bool("parts", false, "Show each message's thinking, tool calls, tool results and images")
	jqExprFlag(chatCmd)

	chatAttachCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")

	chatAttachmentsListCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	chatAttachmentsDeleteCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	chatAttachmentsDeleteCmd.Flags().Bool("yes", false, "Skip the confirmation prompt")
	chatAttachmentsCmd.AddCommand(chatAttachmentsListCmd)
	chatAttachmentsCmd.AddCommand(chatAttachmentsDeleteCmd)

	chatReadCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")

	chatRenameCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")

	chatDeleteCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	chatDeleteCmd.Flags().Bool("yes", false, "Skip the confirmation prompt")

	chatSteerCmd.Flags().StringP("message", "m", "", "Steering message text (required)")

	chatReactCmd.AddCommand(chatReactAddCmd)
	chatReactCmd.AddCommand(chatReactRemoveCmd)
	chatReactCmd.AddCommand(chatReactListCmd)

	chatParticipantsAddCmd.Flags().String("role", "member", "Participant role: member or owner")
	chatParticipantsCmd.AddCommand(chatParticipantsAddCmd)
	chatParticipantsCmd.AddCommand(chatParticipantsRemoveCmd)
	chatParticipantsCmd.AddCommand(chatParticipantsListCmd)

	chatCmd.AddCommand(chatReactCmd)
	chatCmd.AddCommand(chatParticipantsCmd)
	chatCmd.AddCommand(chatAttachCmd)
	chatCmd.AddCommand(chatAttachmentsCmd)
	chatCmd.AddCommand(chatCreateCmd)
	chatListCmd.Flags().StringVar(&chatListKind, "kind", "",
		"only chats of these kinds: direct, routine, issue, agent (comma-separated; default all)")
	// No shorthand collision to worry about here: the root's -q (quiet,
	// cmd_root_headless.go) is a LOCAL root flag, so it is never merged
	// into this subcommand's set — unlike -f, which IS persistent.
	chatListCmd.Flags().StringP("search", "q", "",
		"Case-insensitive search over chat titles (server-side)")
	chatListCmd.Flags().String("chat", "", "Only the chat with this id (server-side filter)")
	chatListCmd.Flags().String("routine", "", "Only chats minted by this routine (pipeline) id (server-side filter)")
	chatListCmd.Flags().Bool("states", false,
		"Also report each chat's live state: running, waiting for an answer or approval, held, or interrupted")
	chatListCmd.Flags().Bool("counts", false,
		"Also report how many chats the agent has of each kind (direct, routine, issue, agent) — the chat sidebar's tab totals")
	chatListCmd.Flags().Bool("with-source", false,
		"Attach each chat's work source — the routine (with run/step) or issue it belongs to — to every row")
	addListPagingFlags(chatListCmd.Flags(), 0)
	chatCmd.AddCommand(chatListCmd)
	chatCmd.AddCommand(newChatSourceCommand())
	chatCmd.AddCommand(chatReadCmd)
	chatCmd.AddCommand(chatRenameCmd)
	chatCmd.AddCommand(chatDeleteCmd)
	chatCmd.AddCommand(chatSteerCmd)

	// Live run stream (#1818). Flags live here with the rest of the chat tree
	// so there is one init to read.
	// No `-f` shorthand: the root command already owns it for --format
	// (main.go), and cobra PANICS on the collision the first time the
	// persistent flags are merged — which is at `chat stream --help`, not at
	// init, so only a run of the real binary catches it.
	chatStreamCmd.Flags().Bool("follow", false, "Keep streaming past the run's terminal event (next run on the same session)")
	chatStreamCmd.Flags().Int64("last-seq", 0, "Resume after this sequence number (from a previous stream's stream.end)")
	chatStreamCmd.Flags().Int("idle", 0, "Give up after N seconds with no event (0 = server default, 300s)")
	chatStreamCmd.Flags().Bool("quiet", false, "Suppress the stderr chatter; the run's text still goes to stdout")
	chatCmd.AddCommand(chatStreamCmd)
}

// parseChatKindCounts reads the X-Chat-Kind-Counts header ("direct=3,routine=150,
// issue=2,agent=0"). An absent or malformed header yields nil: the server
// leaves it off when the count failed, and the list is still valid then.
func parseChatKindCounts(raw string) map[string]int {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	out := map[string]int{}
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return nil
		}
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
			return nil
		}
		out[k] = n
	}
	return out
}

func formatChatKindCountsLine(counts map[string]int) string {
	if counts == nil {
		return "kind totals unavailable"
	}
	parts := make([]string, 0, len(chatkind.All))
	for _, k := range chatkind.All {
		parts = append(parts, fmt.Sprintf("%s %d", k, counts[string(k)]))
	}
	return "totals: " + strings.Join(parts, " · ")
}
