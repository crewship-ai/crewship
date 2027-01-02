package main

// `crewship chat state` and `crewship chat queue`: the Chat v5 run state
// (history run_state: status, interrupt_cause, interrupted_at, stopped_by) and
// the per-chat message queue (WebSocket queue_list / queue_remove /
// queue_send_now, internal/ws/chat_queue.go), plus the label `chat list
// --states` prints.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// chatLiveStateLabel is the STATE cell of `chat list --states`: the one thing
// a chat waits on, most urgent first. "-" when the server reported nothing.
func chatLiveStateLabel(approval, ask, running *bool, interruptedAt, held *string) string {
	switch {
	case approval != nil && *approval:
		return "needs approval"
	case ask != nil && *ask:
		return "needs answer"
	case held != nil && *held != "":
		switch *held {
		case "missing_credential":
			return "held: no credential"
		case "budget_reached":
			return "held: budget reached"
		}
		return "held: " + *held
	case running != nil && *running:
		return "running"
	case interruptedAt != nil && *interruptedAt != "":
		return "interrupted"
	}
	return "-"
}

// chatRunState is the history response's run_state (internal/chatrunstate).
type chatRunState struct {
	Status         string `json:"status" yaml:"status"`
	RunID          string `json:"run_id,omitempty" yaml:"run_id,omitempty"`
	Revision       int64  `json:"revision" yaml:"revision"`
	LastMessageID  string `json:"last_message_id,omitempty" yaml:"last_message_id,omitempty"`
	PartialSaved   bool   `json:"partial_saved" yaml:"partial_saved"`
	InterruptCause string `json:"interrupt_cause,omitempty" yaml:"interrupt_cause,omitempty"`
	InterruptedAt  string `json:"interrupted_at,omitempty" yaml:"interrupted_at,omitempty"`
	StoppedBy      string `json:"stopped_by,omitempty" yaml:"stopped_by,omitempty"`
	HeldReason     string `json:"held_reason,omitempty" yaml:"held_reason,omitempty"`
	WorkID         string `json:"work_id,omitempty" yaml:"work_id,omitempty"`
	StopState      string `json:"stop_state,omitempty" yaml:"stop_state,omitempty"`
	Survived       string `json:"survived_restart,omitempty" yaml:"survived_restart,omitempty"`
}

// chatStateView is what `chat state --format json` prints.
type chatStateView struct {
	ChatID   string        `json:"chat_id" yaml:"chat_id"`
	RunState *chatRunState `json:"run_state" yaml:"run_state"`
}

// interruptCauseText completes "Stopped: …" / "Interrupted: …".
var interruptCauseText = map[string]string{
	"server_restart":    "the server restarted during the run",
	"runtime_lost":      "the agent's runtime was lost",
	"timeout":           "the run timed out",
	"container_stopped": "the agent's container was stopped",
}

// notRunMessagePrefix starts the id of the note under a message the server kept
// but did not run (internal/chatbridge).
const notRunMessagePrefix = "notrun-"

// describeFailedRun is the sentence for a run that ended with an error. The
// chat's run state calls it completed, because nothing is in progress.
func describeFailedRun(run failedRun) string {
	out := "The last run failed"
	if run.Status == "TIMEOUT" {
		out = "The last run reached its time limit"
	}
	out += " (run " + run.ID + ")."
	if run.Error != nil && *run.Error != "" {
		out += " " + *run.Error
	}
	return out
}

type failedRun struct {
	ID     string  `json:"id" yaml:"id"`
	Status string  `json:"status" yaml:"status"`
	Error  *string `json:"error_message" yaml:"error_message"`
}

// describeChatRunState is the human sentence for a run state.
func describeChatRunState(chatID string, st *chatRunState) string {
	if st == nil {
		return "The server did not report a run state for this chat."
	}
	if st.Status == "running" && st.Survived != "" && st.StopState == "" {
		who, reply := "the agent, or a command it started,", "The reply will be lost, and changes to documents may not be saved."
		if st.Survived == "reply_unknown" {
			who, reply = "the agent", "Its reply may be incomplete or lost."
		}
		run := ""
		if st.RunID != "" {
			run = " (run " + st.RunID + ")"
		}
		return fmt.Sprintf("The server restarted and %s is still working%s. %s The chat takes new messages again once it has ended. "+
			"The person who sent its message or a workspace admin can stop it with `crewship chat stop %s`.", who, run, reply, chatID)
	}
	if st.HeldReason == "needs_reconciliation" && st.WorkID != "" {
		// The server lost track of the run (a restart while its runtime may
		// still exist). Nothing frees it on its own: name what to run.
		run := ""
		if st.RunID != "" {
			run = " (run " + st.RunID + ")"
		}
		if why := stopReasonText[st.StopState]; why != "" {
			return fmt.Sprintf("The last run is not finished%s: %s Work item %s holds this chat and its agent until the end is known. "+
				"Try again with `crewship chat stop %s`, or check it with `crewship work get %s`.", run, why, st.WorkID, chatID, st.WorkID)
		}
		return fmt.Sprintf("The last run is not finished: the server lost track of it%s and work item %s waits for reconciliation, "+
			"holding this chat and its agent. Check it with `crewship work get %s`. The person who sent its message or a workspace admin can stop it with `crewship chat stop %s`.",
			run, st.WorkID, st.WorkID, chatID)
	}
	var b strings.Builder
	switch st.Status {
	case "running":
		b.WriteString("An agent run is in progress")
	case "completed":
		if strings.HasPrefix(st.LastMessageID, notRunMessagePrefix) {
			return "The last message was saved but did not run. Read why with `crewship chat " + chatID + "`."
		}
		b.WriteString("The last run finished")
	case "stopped", "interrupted":
		if st.Status == "stopped" {
			b.WriteString("The last run was stopped")
		} else {
			b.WriteString("The last run was interrupted")
		}
		if why, ok := interruptCauseText[st.InterruptCause]; ok {
			b.WriteString(": " + why)
		}
		if st.StoppedBy != "" {
			b.WriteString(" by user " + st.StoppedBy)
		}
		if st.InterruptedAt != "" {
			at := st.InterruptedAt
			if t, err := time.Parse(time.RFC3339, at); err == nil {
				at = t.Local().Format("2006-01-02 15:04")
			}
			b.WriteString(" at " + at)
		}
	case "idle", "":
		b.WriteString("No agent run in this chat yet")
	default:
		b.WriteString("Run state: " + st.Status)
	}
	if st.RunID != "" {
		b.WriteString(" (run " + st.RunID + ")")
	}
	b.WriteString(".")
	if st.PartialSaved {
		b.WriteString(" The partial answer was saved.")
	}
	if st.StopState == "command_may_finish" {
		b.WriteString(" A command the agent had started could not be stopped and may still finish, with its effects.")
	}
	return b.String()
}

var chatStateCmd = &cobra.Command{
	Use:   "state <chat-id>",
	Short: "Show whether the chat's agent run is in progress, finished, stopped or interrupted, and why",
	Long: `Show the server-confirmed state of the chat's latest agent run — what the
web chat says above the composer. A stopped or interrupted run names why it
ended (interrupt_cause: server_restart, runtime_lost, timeout,
container_stopped or stopped_by_person), when (interrupted_at) and, for a
person's stop, who stopped it (stopped_by).

Examples:
  crewship chat state c_abc123
  crewship chat state c_abc123 --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		var head struct {
			RunState *chatRunState `json:"run_state" yaml:"run_state"`
		}
		if err := getJSON(client, "/api/v1/chats/"+url.PathEscape(chatID)+"/messages", &head); err != nil {
			return err
		}
		view := chatStateView{ChatID: chatID, RunState: head.RunState}
		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(view)
		}
		if st := view.RunState; st != nil && st.Status == "completed" && st.RunID != "" && !strings.HasPrefix(st.LastMessageID, notRunMessagePrefix) {
			var run failedRun
			// Best effort: without the run record the state alone is shown.
			if err := getJSON(client, "/api/v1/runs/"+url.PathEscape(st.RunID), &run); err == nil && (run.Status == "FAILED" || run.Status == "TIMEOUT") {
				fmt.Println(sanitizeTerminal(describeFailedRun(run)))
				return nil
			}
		}
		fmt.Println(sanitizeTerminal(describeChatRunState(chatID, view.RunState)))
		return nil
	},
}

// chatQueueItem is one queued message (internal/chatqueue Item).
type chatQueueItem struct {
	ID              string `json:"id" yaml:"id"`
	UserID          string `json:"user_id" yaml:"user_id"`
	Content         string `json:"content" yaml:"content"`
	Attachments     []any  `json:"attachments" yaml:"attachments"`
	Position        int    `json:"position" yaml:"position"`
	State           string `json:"state" yaml:"state"`
	CreatedAt       string `json:"created_at" yaml:"created_at"`
	NotRunReason    string `json:"not_run_reason,omitempty" yaml:"not_run_reason,omitempty"`
	ClientMessageID string `json:"client_message_id,omitempty" yaml:"client_message_id,omitempty"`
}

// chatQueueWait is one saved message waiting for a model credential
// (internal/chatqueue Wait).
type chatQueueWait struct {
	MessageID string `json:"message_id" yaml:"message_id"`
	UserID    string `json:"user_id,omitempty" yaml:"user_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty" yaml:"agent_id,omitempty"`
	Provider  string `json:"provider,omitempty" yaml:"provider,omitempty"`
	State     string `json:"state" yaml:"state"`
	CreatedAt string `json:"created_at" yaml:"created_at"`
}

// chatQueueState is the queue_updated payload (internal/chatbridge QueueState).
type chatQueueState struct {
	ChatID          string          `json:"chat_id" yaml:"chat_id"`
	Items           []chatQueueItem `json:"items" yaml:"items"`
	Paused          bool            `json:"paused" yaml:"paused"`
	CredentialWaits []chatQueueWait `json:"credential_waits" yaml:"credential_waits"`
	// PlaceWaits are saved messages that run once the crew or the server has
	// a free run place.
	PlaceWaits []chatQueueWait `json:"place_waits,omitempty" yaml:"place_waits,omitempty"`
	// HeldReason says why queued items do not start although nothing runs
	// in the chat ("model_credential_missing"); empty otherwise.
	HeldReason string `json:"held_reason,omitempty" yaml:"held_reason,omitempty"`
}

// chatQueueHeldText explains a queue held_reason.
var chatQueueHeldText = map[string]string{
	"model_credential_missing": "they run after the chat's message that waits for a model credential",
	"crew_capacity":            "the crew already runs as many agents as it can at once; they start when one of them finishes",
	"server_capacity":          "the server has no free place to run agents; they start when one frees",
}

// chatQueueNotRunText explains why a paused item did not start
// (internal/chatqueue NotRun* reasons).
var chatQueueNotRunText = map[string]string{
	"authority_revoked":  "its author no longer has access to the chat or agent",
	"authority_required": "its author must confirm access again",
	"author_busy":        "its author's previous message was still running",
}

// chatQueueNotes are the sentences `chat queue list` prints under the table:
// why the queue does not move, which items did not start and why, and the
// messages waiting for a model credential. Server text is sanitized.
func chatQueueNotes(q chatQueueState) []string {
	var notes []string
	if q.HeldReason != "" {
		why, ok := chatQueueHeldText[q.HeldReason]
		if !ok {
			why = "held_reason " + sanitizeTerminal(q.HeldReason)
		}
		notes = append(notes, "Queued messages are held: "+why+".")
	}
	for _, it := range q.Items {
		if it.NotRunReason == "" {
			continue
		}
		why, ok := chatQueueNotRunText[it.NotRunReason]
		if !ok {
			why = sanitizeTerminal(it.NotRunReason)
		}
		notes = append(notes, fmt.Sprintf("Message %s did not start: %s.", sanitizeTerminal(it.ID), why))
	}
	if q.Paused {
		notes = append(notes, fmt.Sprintf("The queue is paused. Run `crewship chat queue send-now %s <id>` to continue.", sanitizeTerminal(q.ChatID)))
	}
	for _, w := range q.CredentialWaits {
		what := "a model credential"
		if w.Provider != "" {
			what = "a credential for " + sanitizeTerminal(w.Provider)
		}
		notes = append(notes, fmt.Sprintf("Message %s waits for %s (%s); it runs once one is added.", sanitizeTerminal(w.MessageID), what, sanitizeTerminal(w.State)))
	}
	for _, w := range q.PlaceWaits {
		notes = append(notes, fmt.Sprintf("Message %s waits for a free run place (%s); it runs once one is free.", sanitizeTerminal(w.MessageID), sanitizeTerminal(w.State)))
	}
	return notes
}

// chatQueueResult is the queue_action_result payload.
type chatQueueResult struct {
	ChatID    string `json:"session_id" yaml:"session_id"`
	ItemID    string `json:"item_id" yaml:"item_id"`
	Action    string `json:"action" yaml:"action"`
	OK        bool   `json:"ok" yaml:"ok"`
	Started   *bool  `json:"started,omitempty" yaml:"started,omitempty"`
	Error     string `json:"error,omitempty" yaml:"error,omitempty"`
	RequestID string `json:"request_id,omitempty" yaml:"request_id,omitempty"`
}

const chatQueueDefaultWait = 15 * time.Second

var errChatQueueNoAnswer = errors.New("the server did not answer the queue request")

// awaitQueueFrame reads src until the answer to one queue request arrives:
// the chat's queue_updated (requestID "") or the queue_action_result carrying
// requestID. An error frame for the chat (access denied, queue not
// available) or one that closes the connection ends the wait with its reason.
func awaitQueueFrame(src chatEventSource, chatID, requestID string, timeout time.Duration) (json.RawMessage, error) {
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
			return nil, fmt.Errorf("%w within %s", errChatQueueNoAnswer, timeout)
		case r := <-reads:
			if r.err != nil {
				return nil, fmt.Errorf("ws read: %w", r.err)
			}
			if reason, ok := cli.CloseReason(r.msg); ok {
				if r.msg.Channel == "" || r.msg.Channel == channel {
					return nil, fmt.Errorf("server refused the queue request: %s", reason)
				}
				continue
			}
			switch {
			case requestID == "" && r.msg.Type == "queue_updated" && r.msg.Channel == channel:
				return r.msg.Payload, nil
			case requestID != "" && r.msg.Type == "queue_action_result":
				var p struct {
					RequestID string `json:"request_id" yaml:"request_id"`
				}
				if json.Unmarshal(r.msg.Payload, &p) == nil && p.RequestID == requestID {
					return r.msg.Payload, nil
				}
			}
		}
	}
}

// openChatQueueSocket connects for one queue request. A restricted member's
// chat has no socket and so no queue.
func openChatQueueSocket(client *cli.Client, chatID string) (*cli.WSClient, error) {
	restricted, err := restrictedChatProfile(client, chatID)
	if err != nil {
		return nil, err
	}
	if restricted {
		return nil, fmt.Errorf("chat %s is a restricted member's chat, which has no message queue", chatID)
	}
	wsToken, err := cli.WSTokenFromServer(client)
	if err != nil {
		return nil, fmt.Errorf("get WS token: %w", err)
	}
	return cli.NewWSClient(streamServerURL(), wsToken)
}

// queueActionErrorText explains a failed queue_action_result.
func queueActionErrorText(res chatQueueResult) error {
	switch res.Error {
	case "not_found":
		return fmt.Errorf("queued message %s is not in chat %s's queue (already sent or removed?)", res.ItemID, res.ChatID)
	case "not_author":
		return fmt.Errorf("only the person who queued message %s can remove it or send it now", res.ItemID)
	}
	return fmt.Errorf("the chat queue is not available right now (%s); try again", res.Error)
}

var chatQueueCmd = &cobra.Command{
	Use:   "queue",
	Short: "List, remove or send now the messages queued in a chat while the agent works",
	Long: `A message sent while the agent is still answering in this chat waits in the
chat's queue and runs when the current run ends. A sender that opts in to
queueing (the web chat, or run/ask/chat start with --queue-if-busy) also
waits here while the agent is busy elsewhere: in another chat, an assignment,
a routine step, a webhook or a schedule. The agent then takes the chat that
has waited longest first. After a stop or a failed run the queue pauses until
someone sends a queued message now. These commands are the queue rows above
the web chat's composer; they speak the WebSocket queue verbs.`,
}

var chatQueueListCmd = &cobra.Command{
	Use:   "list <chat-id>",
	Short: "List the chat's queued messages, why they are held, and the messages waiting for a model credential",
	Example: `  crewship chat queue list c_abc123
  crewship chat queue list c_abc123 --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		timeout, _ := cmd.Flags().GetDuration("timeout")
		ws, err := openChatQueueSocket(client, chatID)
		if err != nil {
			return err
		}
		defer ws.Close()
		if err := ws.QueueRequest("queue_list", chatID, "", ""); err != nil {
			return fmt.Errorf("send queue_list: %w", err)
		}
		raw, err := awaitQueueFrame(ws, chatID, "", timeout)
		if err != nil {
			return err
		}
		var q chatQueueState
		if err := json.Unmarshal(raw, &q); err != nil {
			return fmt.Errorf("parse queue: %w", err)
		}
		if q.ChatID == "" {
			q.ChatID = chatID
		}
		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(q)
		}
		if len(q.Items) == 0 && len(q.CredentialWaits) == 0 && len(q.PlaceWaits) == 0 {
			fmt.Printf("Nothing is queued in chat %s.\n", chatID)
			return nil
		}
		if len(q.Items) > 0 {
			if err := f.Auto(q.Items, []string{"ID", "POS IN CHAT", "STATE", "RECEIVED (UTC)", "FROM", "MESSAGE"}, chatQueueRows(q)); err != nil {
				return err
			}
		}
		for _, line := range chatQueueNotes(q) {
			fmt.Println(line)
		}
		return nil
	},
}

// Go's RFC3339 parser also accepts some non-wire forms such as +24:00.
var chatQueueTimestamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)

func queueReceivedUTC(raw string) string {
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || !chatQueueTimestamp.MatchString(raw) || !at.After(time.Unix(0, 0)) {
		return "-"
	}
	return at.UTC().Format("2006-01-02 15:04:05")
}

// chatQueueRows is the queue table. Queued messages are other people's text
// in a shared chat, so every cell is printed without control characters.
func chatQueueRows(q chatQueueState) [][]string {
	rows := make([][]string, 0, len(q.Items))
	for _, it := range q.Items {
		text := strings.Join(strings.Fields(sanitizeTerminal(it.Content)), " ")
		if n := len(it.Attachments); n > 0 {
			text = fmt.Sprintf("%s [+%d file(s)]", text, n)
		}
		rows = append(rows, []string{sanitizeTerminal(it.ID), fmt.Sprint(it.Position), sanitizeTerminal(it.State), queueReceivedUTC(it.CreatedAt), sanitizeTerminal(it.UserID), truncateString(text, 48)})
	}
	return rows
}

// runChatQueueAction is `chat queue remove` and `chat queue send-now`.
func runChatQueueAction(cmd *cobra.Command, verb, chatID, itemID string) error {
	client, err := requireAuthAndWorkspace()
	if err != nil {
		return err
	}
	timeout, _ := cmd.Flags().GetDuration("timeout")
	ws, err := openChatQueueSocket(client, chatID)
	if err != nil {
		return err
	}
	defer ws.Close()
	requestID := uuid.NewString()
	if err := ws.QueueRequest(verb, chatID, itemID, requestID); err != nil {
		return fmt.Errorf("send %s: %w", verb, err)
	}
	raw, err := awaitQueueFrame(ws, chatID, requestID, timeout)
	if err != nil {
		return err
	}
	var res chatQueueResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("parse queue result: %w", err)
	}
	if res.ChatID == "" {
		res.ChatID = chatID
	}
	if res.ItemID == "" {
		res.ItemID = itemID
	}
	if !res.OK {
		return queueActionErrorText(res)
	}
	f := newFormatter()
	if !f.RoutesToHuman() {
		return f.Machine(res)
	}
	switch {
	case verb == "queue_remove":
		cli.PrintSuccess(fmt.Sprintf("Removed queued message %s from chat %s.", itemID, chatID))
	case res.Started != nil && *res.Started:
		cli.PrintSuccess(fmt.Sprintf("Sent queued message %s; the agent is answering it. Follow it with `crewship chat stream %s`.", itemID, chatID))
	default:
		cli.PrintSuccess(fmt.Sprintf("Queued message %s moved to the front of chat %s; it runs when the current run ends.", itemID, chatID))
	}
	return nil
}

var chatQueueRemoveCmd = &cobra.Command{
	Use:     "remove <chat-id> <item-id>",
	Aliases: []string{"rm", "delete", "cancel"},
	Short:   "Remove (cancel) one of your queued messages before it runs",
	Example: `  crewship chat queue remove c_abc123 cq_0f3a
  crewship chat queue cancel c_abc123 cq_0f3a --format json`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runChatQueueAction(cmd, "queue_remove", args[0], args[1])
	},
}

var chatQueueSendNowCmd = &cobra.Command{
	Use:   "send-now <chat-id> <item-id>",
	Short: "Move one of your queued messages to the front; it starts at once when the chat is idle",
	Example: `  crewship chat queue send-now c_abc123 cq_0f3a
  crewship chat queue send-now c_abc123 cq_0f3a --format json`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runChatQueueAction(cmd, "queue_send_now", args[0], args[1])
	},
}

func init() {
	for _, c := range []*cobra.Command{chatQueueListCmd, chatQueueRemoveCmd, chatQueueSendNowCmd} {
		c.Flags().Duration("timeout", chatQueueDefaultWait, "How long to wait for the server's answer")
	}
	chatQueueCmd.AddCommand(chatQueueListCmd, chatQueueRemoveCmd, chatQueueSendNowCmd)
	chatCmd.AddCommand(chatStateCmd, chatQueueCmd)
}
