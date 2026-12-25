package main

// `crewship chat answer-again`, `edit-last`, `context` and `start`: the Chat
// v5 routes (components/features/chat/v5/BACKEND-API.md).
//
// answer-again and edit-last are the versioned Answer again and Edit of the
// web chat: the server supersedes the old answer (and, for an edit, the old
// message) and runs again, instead of `chat retry` / `chat edit`, which send
// a new turn. Both act on the history revision they read first, so a chat that
// changed in between answers 409 conversation_changed instead of rewriting
// what someone else just added. One idempotency key covers a command's
// retries; pass --idempotency-key to repeat an action without running it twice.
//
// The paths are written out at each call site so the CLI parity check reads
// them (see cmd_issue_attachments.go).

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

// The server enforces the configured limit and validates large workbooks.
const (
	chatStartFileLimit  int64 = 80 << 20
	chatStartBatchLimit       = 2 * chatStartFileLimit
)

// chatHistoryHead is what answer-again and edit-last need from the history.
type chatHistoryHead struct {
	Messages []map[string]any `json:"messages" yaml:"messages"`
	Revision *int64           `json:"revision" yaml:"revision"`
	Context  map[string]any   `json:"context" yaml:"context"`
}

func readChatHead(client *cli.Client, chatID string) (chatHistoryHead, error) {
	var head chatHistoryHead
	err := getJSON(client, "/api/v1/chats/"+url.PathEscape(chatID)+"/messages", &head)
	return head, err
}

// newCLIIdempotencyKey is a fresh key when the caller gave none.
func newCLIIdempotencyKey(given string) string {
	if given = strings.TrimSpace(given); given != "" {
		return given
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "cli-" + hex.EncodeToString(b[:])
}

// answerAgainTurn is the turn answer-again names: the last message, which is
// the answer, or the person's own message when it has no answer.
func answerAgainTurn(messages []map[string]any) string {
	if len(messages) == 0 {
		return ""
	}
	id, _ := messages[len(messages)-1]["id"].(string)
	return id
}

// lastUserMessageID is the id of the chat's last person's message.
func lastUserMessageID(messages []map[string]any) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if role, _ := messages[i]["role"].(string); strings.EqualFold(role, "user") {
			id, _ := messages[i]["id"].(string)
			return id
		}
	}
	return ""
}

// rerunAccepted is the 202 body of answer-again and edit-last.
type rerunAccepted struct {
	Status               string   `json:"status" yaml:"status"`
	Kind                 string   `json:"kind" yaml:"kind"`
	RunID                string   `json:"run_id" yaml:"run_id"`
	TriggerMessageID     string   `json:"trigger_message_id" yaml:"trigger_message_id"`
	SupersededMessageIDs []string `json:"superseded_message_ids" yaml:"superseded_message_ids"`
	Revision             int64    `json:"revision" yaml:"revision"`
}

func printRerunAccepted(chatID string, out rerunAccepted) error {
	f := newFormatter()
	if !f.RoutesToHuman() {
		return f.Machine(out)
	}
	what := "Answering again"
	if out.Kind == "edit_last" {
		what = "Running your edited message"
	}
	cli.PrintSuccess(fmt.Sprintf("%s in chat %s (run %s). Follow it with `crewship chat stream %s`.", what, chatID, out.RunID, chatID))
	return nil
}

var chatAnswerAgainCmd = &cobra.Command{
	Use:   "answer-again <chat-id>",
	Short: "Answer the last message again; the earlier answer is kept as a version",
	Long: `Run the chat's last message again — the web chat's Answer again. The new
answer replaces the last one, which stays readable as an earlier version
(history ?versions=1). Files or actions from the earlier answer stay as they
are. Only the last answer can be answered again, and only by the person who
wrote the message it answers.

The command reads the chat's revision first; if the chat changes before the
server acts, it answers 409 conversation_changed and nothing is rerun.

Examples:
  crewship chat answer-again c_abc123
  crewship chat answer-again c_abc123 --format json`,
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
		head, err := readChatHead(client, chatID)
		if err != nil {
			return err
		}
		turn := answerAgainTurn(head.Messages)
		if turn == "" {
			return fmt.Errorf("chat %s has no message to answer again", chatID)
		}
		body := map[string]any{"turn_id": turn}
		if head.Revision != nil {
			body["expected_revision"] = *head.Revision
		}
		key, _ := cmd.Flags().GetString("idempotency-key")
		var out rerunAccepted
		if err := postJSON(client.WithHeader("Idempotency-Key", newCLIIdempotencyKey(key)),
			"/api/v1/agents/"+url.PathEscape(agentID)+"/chats/"+url.PathEscape(chatID)+"/answer-again", body, &out); err != nil {
			return err
		}
		return printRerunAccepted(chatID, out)
	},
}

var chatEditLastCmd = &cobra.Command{
	Use:   "edit-last <chat-id>",
	Short: "Replace your last message and run it; the old message and answer are kept as a version",
	Long: `Replace the chat's last message with new text and run it — the web chat's
edit of the last message. The old message and its answer stay readable as an
earlier version. Only your own last message can be edited. A Page the message
was sent with is attached again, resolved fresh; a message with Sheet
references cannot be edited (send a new one).

Examples:
  crewship chat edit-last c_abc123 --text "use the staging database"`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		text, _ := cmd.Flags().GetString("text")
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("--text is required")
		}
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}
		head, err := readChatHead(client, chatID)
		if err != nil {
			return err
		}
		messageID := lastUserMessageID(head.Messages)
		if messageID == "" {
			return fmt.Errorf("chat %s has no message to edit", chatID)
		}
		body := map[string]any{"message_id": messageID, "content": text}
		if head.Revision != nil {
			body["expected_revision"] = *head.Revision
		}
		key, _ := cmd.Flags().GetString("idempotency-key")
		var out rerunAccepted
		if err := postJSON(client.WithHeader("Idempotency-Key", newCLIIdempotencyKey(key)),
			"/api/v1/agents/"+url.PathEscape(agentID)+"/chats/"+url.PathEscape(chatID)+"/edit-last", body, &out); err != nil {
			return err
		}
		return printRerunAccepted(chatID, out)
	},
}

// chatContextView is what `chat context` prints.
type chatContextView struct {
	ChatID  string         `json:"chat_id" yaml:"chat_id"`
	Report  map[string]any `json:"context,omitempty" yaml:"context,omitempty"`
	Summary map[string]any `json:"summary,omitempty" yaml:"summary,omitempty"`
}

func contextNumber(m map[string]any, key string) int64 {
	if v, ok := m[key].(float64); ok {
		return int64(v)
	}
	return 0
}

var chatContextCmd = &cobra.Command{
	Use:   "context <chat-id>",
	Short: "Show how much context the agent's last run used and the summary of older messages",
	Long: `Show the chat's newest context report — the composer's context meter —
and, when older messages reach the agent as a summary, that summary (the
"Older messages are summarised for the agent" divider). Token figures are
estimates. A summary withheld by strict content privacy is reported as not
available.

Examples:
  crewship chat context c_abc123
  crewship chat context c_abc123 --format json`,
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
		head, err := readChatHead(client, chatID)
		if err != nil {
			return err
		}
		view := chatContextView{ChatID: chatID, Report: head.Context}
		if err := getJSON(client, "/api/v1/agents/"+url.PathEscape(agentID)+"/chats/"+url.PathEscape(chatID)+"/context-summary", &view.Summary); err != nil {
			return err
		}
		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(view)
		}
		if view.Report == nil {
			fmt.Println("No run has reported its context in this chat yet.")
		} else {
			prompt, window := contextNumber(view.Report, "prompt_tokens"), contextNumber(view.Report, "window_tokens")
			if window > 0 {
				fmt.Printf("Context: about %d of %d tokens (%d%%)\n", prompt, window, prompt*100/window)
			} else {
				fmt.Printf("Context: about %d tokens (model window unknown)\n", prompt)
			}
			fmt.Printf("History: %d messages in full, %d summarised, %d dropped\n",
				contextNumber(view.Report, "history_messages"), contextNumber(view.Report, "summarized_messages"), contextNumber(view.Report, "dropped_messages"))
		}
		if available, _ := view.Summary["available"].(bool); available {
			summary, _ := view.Summary["summary"].(string)
			fmt.Printf("\nOlder messages are summarised for the agent:\n%s\n", sanitizeTerminal(summary))
		} else if summarized, _ := view.Report["summarized"].(bool); summarized {
			fmt.Println("\nOlder messages are summarised for the agent; the summary is not available.")
		}
		return nil
	},
}

// chatStartResult is the chats/start response.
type chatStartResult struct {
	ChatID      string           `json:"chat_id" yaml:"chat_id"`
	MessageID   string           `json:"message_id,omitempty" yaml:"message_id,omitempty"`
	State       string           `json:"state" yaml:"state"`
	ItemID      string           `json:"item_id,omitempty" yaml:"item_id,omitempty"`
	Replayed    bool             `json:"replayed" yaml:"replayed"`
	Duplicate   bool             `json:"duplicate,omitempty" yaml:"duplicate,omitempty"`
	Attachments []map[string]any `json:"attachments" yaml:"attachments"`
}

// chatUploadForm keeps only the multipart framing in memory. Interleave
// the headers with open files so preflight and transfer use the same handles.
type chatUploadForm struct {
	io.Reader
	contentLength int64
	files         []*os.File
	temporary     []string
}

func (form *chatUploadForm) cleanup() {
	for _, file := range form.files {
		file.Close()
	}
	for _, path := range form.temporary {
		os.Remove(path)
	}
}

// An early EOF must abort the request before the next multipart boundary.
type chatFilePart struct {
	file      *os.File
	remaining int64
}

func (part *chatFilePart) Read(p []byte) (int, error) {
	n, err := part.file.Read(p)
	part.remaining -= int64(n)
	if part.remaining < 0 || err == io.EOF && part.remaining != 0 {
		return 0, fmt.Errorf("attachment size changed during upload")
	}
	return n, err
}

func chatStartForm(requestID, text string, files []string, queueIfBusy bool) (*chatUploadForm, string, error) {
	return chatMultipartForm(files, true, func(mw *multipart.Writer) {
		_ = mw.WriteField("client_request_id", requestID)
		_ = mw.WriteField("content", text)
		if strings.TrimSpace(text) != "" {
			_ = mw.WriteField("send", "true")
		}
		if queueIfBusy {
			_ = mw.WriteField("queue_if_busy", "true")
		}
	})
}

func chatMultipartForm(paths []string, allowWorkbook bool, fields func(*multipart.Writer)) (*chatUploadForm, string, error) {
	if len(paths) > 8 {
		return nil, "", fmt.Errorf("a chat start accepts at most 8 files")
	}
	form := &chatUploadForm{}
	defer func() {
		if form.Reader == nil {
			form.cleanup()
		}
	}()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if fields != nil {
		fields(mw)
	}
	var parts []io.Reader
	var total, ordinary int64
	const workbookLimit = ratelimitcfg.MaxWorkbookMiB << 20
	const batchLimit = max(chatStartBatchLimit, workbookLimit)
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return nil, "", err
		}
		form.files = append(form.files, file)
		info, err := file.Stat()
		if err != nil {
			return nil, "", err
		}
		limit := chatStartFileLimit
		if allowWorkbook {
			switch strings.ToLower(filepath.Ext(path)) {
			case ".xlsx", ".xlsm":
				limit = workbookLimit
			}
		}
		size := info.Size()
		if !info.Mode().IsRegular() {
			// Pipes have no reliable size. Check them before sending the form
			// without keeping their contents in memory.
			tmp, err := os.CreateTemp("", "crewship-attachment-*")
			if err != nil {
				return nil, "", err
			}
			form.files = append(form.files, tmp)
			form.temporary = append(form.temporary, tmp.Name())
			size, err = io.Copy(tmp, io.LimitReader(file, min(limit, batchLimit-total)+1))
			if err != nil {
				return nil, "", err
			}
			if _, err = tmp.Seek(0, io.SeekStart); err != nil {
				return nil, "", err
			}
			file = tmp
		}
		if size > limit {
			return nil, "", fmt.Errorf("%s exceeds the %s limit", filepath.Base(path), binaryBytes(limit))
		}
		// The server counts all files through 80 MiB toward the ordinary budget.
		if size <= chatStartFileLimit {
			ordinary += size
		}
		if ordinary > chatStartBatchLimit {
			return nil, "", fmt.Errorf("files exceed the %s limit of one start", binaryBytes(chatStartBatchLimit))
		}
		total += size
		if total > batchLimit {
			return nil, "", fmt.Errorf("files exceed the %s limit of one start", binaryBytes(batchLimit))
		}
		if _, err := mw.CreateFormFile("file", filepath.Base(path)); err != nil {
			return nil, "", err
		}
		form.contentLength += int64(buf.Len()) + size
		parts = append(parts, bytes.NewReader(buf.Bytes()), &chatFilePart{file, size})
		buf = bytes.Buffer{}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	form.contentLength += int64(buf.Len()) // final boundary
	form.Reader = io.MultiReader(append(parts, &buf)...)
	return form, mw.FormDataContentType(), nil
}

var chatStartCmd = &cobra.Command{
	Use:   "start <agent-slug-or-id>",
	Short: "Start a new chat with its first message and files in one step",
	Long: `Create a chat, attach files and send the first message as one idempotent
step — the web New chat page's Send. A retry with the same --request-id
returns the same chat instead of creating another. Without --text the chat is
only prepared (files attached, nothing sent).

Restricted members start chats with ` + "`crewship run`" + ` instead; this
answers 403 restricted_member for them.

Examples:
  crewship chat start atlas --text "Summarise the Q3 loan book"
  crewship chat start atlas --text "Check this" --file ./loans.xlsx
  crewship chat start atlas --text "Again" --request-id my-q3-start`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		text, _ := cmd.Flags().GetString("text")
		files, _ := cmd.Flags().GetStringArray("file")
		if strings.TrimSpace(text) == "" && len(files) == 0 {
			return fmt.Errorf("--text or --file is required")
		}
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}
		given, _ := cmd.Flags().GetString("request-id")
		requestID := newCLIIdempotencyKey(given)
		queueIfBusy, _ := cmd.Flags().GetBool("queue-if-busy")
		client = client.WithoutPostReplay()
		var out chatStartResult
		var resp *http.Response
		if len(files) == 0 {
			body := map[string]any{"client_request_id": requestID, "content": text, "send": true}
			if queueIfBusy {
				body["queue_if_busy"] = true
			}
			resp, err = client.Post("/api/v1/agents/"+url.PathEscape(agentID)+"/chats/start", body)
		} else {
			form, contentType, formErr := chatStartForm(requestID, text, files, queueIfBusy)
			if formErr != nil {
				return formErr
			}
			defer form.cleanup()
			resp, err = postMultipart(cmd.Context(), client, "/api/v1/agents/"+url.PathEscape(agentID)+"/chats/start", contentType, form)
		}
		if err != nil || uncertainStartResponse(resp) {
			if resp != nil {
				resp.Body.Close()
			}
			return unconfirmedStart("Chat start", "--request-id", requestID, resp, err)
		}
		if err := cli.CheckError(resp); err != nil {
			if api, ok := err.(*cli.APIError); ok {
				code, _ := api.Extensions["code"].(string)
				chat, _ := api.Extensions["chat_id"].(string)
				if api.Status == http.StatusConflict && code == "in_progress" || api.Status == http.StatusTooManyRequests && chat != "" {
					message := "The first message is still being sent."
					if api.Status == http.StatusTooManyRequests {
						message = "The chat was created but the server is busy."
						code = "server_capacity"
					}
					return api.Redacted(message+" Check the chat and retry with the same arguments and --request-id "+shellArg(requestID)+".", map[string]any{"code": code, "request_id": requestID})
				}
			}
			return err
		}
		if err := cli.ReadJSON(resp, &out); err != nil || out.ChatID == "" || out.State == "" {
			return unconfirmedStart("Chat start", "--request-id", requestID, resp, err)
		}
		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(out)
		}
		if out.Duplicate {
			cli.PrintSuccess(fmt.Sprintf("Chat %s: this message was already sent with this request id (%s); nothing ran again.", out.ChatID, out.State))
			fmt.Fprintln(os.Stderr, "request id: "+requestID)
			return nil
		}
		switch out.State {
		case "sent", "sending":
			cli.PrintSuccess(fmt.Sprintf("Started chat %s. Follow the answer with `crewship chat stream %s`.", out.ChatID, out.ChatID))
		case "prepared":
			cli.PrintSuccess(fmt.Sprintf("Prepared chat %s with %d file(s); nothing was sent.", out.ChatID, len(out.Attachments)))
		case "queued":
			// Only a client that sends queue_if_busy (--queue-if-busy) is
			// answered this way.
			cli.PrintSuccess(fmt.Sprintf("Chat %s: the agent is busy, so your message is queued (%s) and runs once it is free. Remove it with `crewship chat queue remove %s %s`.", out.ChatID, out.ItemID, out.ChatID, out.ItemID))
		default:
			cli.PrintSuccess(fmt.Sprintf("Chat %s saved your message but did not run it (%s). See `crewship chat %s`.", out.ChatID, out.State, out.ChatID))
		}
		fmt.Fprintln(os.Stderr, "request id: "+requestID)
		return nil
	},
}

func init() {
	for _, c := range []*cobra.Command{chatAnswerAgainCmd, chatEditLastCmd, chatContextCmd} {
		c.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	}
	for _, c := range []*cobra.Command{chatAnswerAgainCmd, chatEditLastCmd} {
		c.Flags().String("idempotency-key", "", "Repeat an earlier attempt without running it twice")
	}
	chatEditLastCmd.Flags().StringP("text", "t", "", "Replacement message text (required)")
	chatStartCmd.Flags().StringP("text", "t", "", "The first message")
	chatStartCmd.Flags().StringArray("file", nil, "Attach a file (repeatable)")
	chatStartCmd.Flags().String("request-id", "", "Retry an earlier start: the same id returns the same chat")
	chatStartCmd.Flags().Bool("queue-if-busy", false, "If the agent is busy, queue the first message instead of saving it unrun")
	chatCmd.AddCommand(chatAnswerAgainCmd, chatEditLastCmd, chatContextCmd, chatStartCmd)
}
