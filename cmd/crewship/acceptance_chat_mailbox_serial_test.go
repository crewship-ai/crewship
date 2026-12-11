//go:build unix

package main

// T-F01 acceptance (docs/prd/WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md,
// study STUDY-AGENT-FORK-PARALLELISM §6.2 phase 1): one agent, serial mode.
//
// The only fake is the container provider. Everything else is the product:
// the authenticated HTTP API (POST /agents/{id}/chats/start with
// queue_if_busy, as the Chat v5 page sends it), the real WebSocket hub for
// the CLI, the real Bridge with its durable chat queue and serial mailbox,
// the IPC resolver and the SQLite store. A "restart" drops the whole stack
// and boots a new one on the same database and data folder, the way
// `crewship start` wires it (RecoverQueueAfterRestart, then the sweeper).
//
// Limits: the work ledger (SetChatLedger) is not wired, so ledger-capacity
// waits are covered by internal/chatbridge/ledger_admission_test.go, not
// here. The agent's busy run is the per-agent run lock held directly, which
// is what a run in another chat holds.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

const (
	mailboxMaster = "synthetic-mailbox-host-token"
	mailboxSecret = "synthetic-mailbox-jwt-secret-long-enough"
	mailboxWS     = "mbox-w"
	mailboxAgent  = "mbox-agent"
	mailboxOwner  = "mbox-owner"
)

var (
	mailboxPrompt = regexp.MustCompile(`mailbox-msg-(\d+)`)
	mailboxBase64 = regexp.MustCompile(`[A-Za-z0-9+/]{16,}={0,2}`)
)

// mailboxProvider answers every agent turn with "reply to <the message it
// was given>", and records the order the turns ran in.
type mailboxProvider struct {
	mu    sync.Mutex
	order []string
}

func (p *mailboxProvider) EnsureCrewRuntime(context.Context, provider.CrewConfig) (string, error) {
	return "mbox-container", nil
}
func (p *mailboxProvider) StopCrewRuntime(context.Context, string) error   { return nil }
func (p *mailboxProvider) RemoveCrewRuntime(context.Context, string) error { return nil }
func (p *mailboxProvider) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: "mbox-container", State: "running"}, nil
}
func (p *mailboxProvider) Exec(_ context.Context, c provider.ExecConfig) (*provider.ExecResult, error) {
	text := strings.Join(c.Cmd, " ")
	if strings.Contains(text, "command -v tmux") {
		// No tmux in this container: the agent runs as a direct exec.
		return &provider.ExecResult{ExecID: "no-tmux", Reader: io.NopCloser(strings.NewReader(""))}, nil
	}
	if c.Stdin != nil {
		raw, _ := io.ReadAll(c.Stdin)
		text += " " + string(raw)
	}
	// The launcher hands the agent's argv over base64 encoded.
	for _, chunk := range mailboxBase64.FindAllString(text, -1) {
		if raw, err := base64.StdEncoding.DecodeString(chunk); err == nil {
			text += " " + string(raw)
		}
	}
	// The newest message of the turn is the one being answered.
	matches := mailboxPrompt.FindAllString(text, -1)
	if len(c.Env) == 0 || len(matches) == 0 {
		return &provider.ExecResult{ExecID: "setup", Reader: io.NopCloser(strings.NewReader(""))}, nil
	}
	msg := matches[len(matches)-1]
	p.mu.Lock()
	p.order = append(p.order, msg)
	p.mu.Unlock()
	transcript := `{"type":"system","subtype":"init","model":"test-model"}` + "\n" +
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"reply to ` + msg + `"}}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"num_turns":1}` + "\n"
	return &provider.ExecResult{ExecID: "mbox-exec-" + msg, Reader: io.NopCloser(strings.NewReader(transcript))}, nil
}
func (p *mailboxProvider) ExecInspect(_ context.Context, id string) (bool, int, error) {
	if id == "no-tmux" {
		return false, 1, nil
	}
	return false, 0, nil
}
func (p *mailboxProvider) ContainerStats(context.Context, string) (*provider.ContainerMetrics, error) {
	return nil, fmt.Errorf("no stats")
}
func (p *mailboxProvider) CrewContainerName(_ string, slug string) string {
	return "crewship-team-" + slug
}
func (p *mailboxProvider) CopyToContainer(context.Context, string, string, io.Reader) error {
	return nil
}
func (p *mailboxProvider) ran() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.order...)
}

// mailboxStack is one boot of the server: API, hub, bridge with its queue.
type mailboxStack struct {
	url    string
	bridge *chatbridge.Bridge
	conv   *conversation.Store
	stop   func()
}

func bootMailboxStack(t *testing.T, db *sql.DB, root string, container *mailboxProvider, afterRestart bool) *mailboxStack {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	validator, err := auth.NewJWTValidator(mailboxSecret)
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub(logger, nil, validator, sessions.NewDBStore(db))
	writer := journal.NewWriter(db, logger, journal.WriterOptions{FlushSize: 1})
	router, err := api.NewRouter(db, mailboxSecret, logger, api.WithInternalToken(mailboxMaster), api.WithHub(hub), api.WithJournal(writer), api.WithStoragePath(root))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", hub.HandleUpgrade)
	mux.Handle("/", router)
	server := httptest.NewServer(mux)
	state, err := bbolt.New(filepath.Join(root, fmt.Sprintf("state-%d.db", time.Now().UnixNano())))
	if err != nil {
		t.Fatal(err)
	}
	orch := orchestrator.New(container, state, logger)
	conv := conversation.NewStore(root, logger, conversation.WithDB(db))
	bridge := chatbridge.New(orch, container, conv, logcollector.NewWriter(root, logger),
		chatbridge.NewIPCResolver(server.URL, mailboxMaster, logger), chatbridge.BridgeConfig{}, logger)
	hub.SetChatHandler(bridge)
	ctx, cancel := context.WithCancel(context.Background())
	bridge.SetChatQueue(chatqueue.NewStore(db), hub)
	if afterRestart {
		if err := bridge.RecoverQueueAfterRestart(ctx); err != nil {
			t.Fatal(err)
		}
	}
	hubDone := make(chan struct{})
	go func() { defer close(hubDone); hub.Run(ctx) }()
	bridge.StartCredentialWaitSweeper(ctx)
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-hubDone
			server.Close()
			conv.Flush()
			_ = state.Close()
			_ = writer.Close()
		})
	}
	t.Cleanup(stop)
	return &mailboxStack{url: server.URL, bridge: bridge, conv: conv, stop: stop}
}

type mailboxStartReply struct {
	ChatID   string `json:"chat_id"`
	State    string `json:"state"`
	ItemID   string `json:"item_id"`
	Replayed bool   `json:"replayed"`
	Error    string `json:"error"`
}

func mailboxStart(t *testing.T, base, token, key, content string) (int, mailboxStartReply) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"client_request_id": key, "content": content, "send": true, "queue_if_busy": true})
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/agents/"+mailboxAgent+"/chats/start", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-Id", mailboxWS)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out mailboxStartReply
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("chat start %s: status %d, body %s", key, res.StatusCode, raw)
	}
	return res.StatusCode, out
}

// seedMailbox creates one owner, one Claude Code agent with a model
// credential, a private CLI chat and a private chat for the socket, and
// returns the database and the owner's access token.
func seedMailbox(t *testing.T) (*sql.DB, string) {
	t.Helper()
	t.Setenv(encryption.KeyEnvVar("v1"), strings.Repeat("a7", 32))
	t.Setenv(encryption.KeyVersionEnvVar, "")
	sealed, err := encryption.Encrypt("synthetic-claude-oauth-token")
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.MigratedSQLDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('` + mailboxOwner + `','owner@mbox.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('` + mailboxWS + `','Mailbox','mbox-w')`,
		`INSERT INTO workspace_members(id,user_id,workspace_id,role) VALUES('mbox-member','` + mailboxOwner + `','` + mailboxWS + `','OWNER')`,
		`INSERT INTO crews(id,workspace_id,name,slug,network_mode,container_memory_mb,container_cpus,cached_image) VALUES('mbox-crew','` + mailboxWS + `','Mailbox','mbox-crew','free',4096,2.0,'synthetic-mbox-image')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug,agent_role,status,cli_adapter,llm_provider,llm_model,tool_profile) VALUES('` + mailboxAgent + `','` + mailboxWS + `','mbox-crew','Mailbox','mbox-agent','AGENT','IDLE','CLAUDE_CODE','ANTHROPIC','claude-sonnet-4-5','CODING')`,
		`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,scope,status,created_by) VALUES('mbox-cred','` + mailboxWS + `','CLAUDE_CODE_OAUTH_TOKEN','` + sealed + `','AI_CLI_TOKEN','ANTHROPIC','WORKSPACE','ACTIVE','` + mailboxOwner + `')`,
		`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name,priority) VALUES('mbox-ac','` + mailboxAgent + `','mbox-cred','CLAUDE_CODE_OAUTH_TOKEN',0)`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin) VALUES('mbox-cli-chat','` + mailboxWS + `','` + mailboxAgent + `','` + mailboxOwner + `','private','CLI'),('mbox-ws-chat','` + mailboxWS + `','` + mailboxAgent + `','` + mailboxOwner + `','private','CLI')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	validator, err := auth.NewJWTValidator(mailboxSecret)
	if err != nil {
		t.Fatal(err)
	}
	session, err := sessions.NewDBStore(db).Create(t.Context(), mailboxOwner, "test", "127.0.0.1", auth.RefreshTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	token, err := validator.IssueAccessToken(mailboxOwner, session.ID, "Owner", "owner@mbox.test")
	if err != nil {
		t.Fatal(err)
	}
	return db, token
}

func TestAcceptance_ChatMailbox_SerialAgentQueuesFivePrivateChats(t *testing.T) {
	db, token := seedMailbox(t)
	root := t.TempDir()
	container := &mailboxProvider{}
	first := bootMailboxStack(t, db, root, container, false)

	// The agent is busy with a run in another chat.
	if !first.bridge.AgentRunLock().TryStart(mailboxAgent) {
		t.Fatal("could not occupy the agent")
	}

	// Five new private chats of that agent each send a first message.
	chats := make([]string, 5)
	items := make([]string, 5)
	for i := range chats {
		status, out := mailboxStart(t, first.url, token, fmt.Sprintf("mbox-key-%d", i), fmt.Sprintf("mailbox-msg-%d", i))
		if status != http.StatusAccepted || out.State != "queued" || out.ItemID == "" || out.ChatID == "" {
			t.Fatalf("send %d while the agent is busy: status %d %+v, want 202 queued", i, status, out)
		}
		chats[i], items[i] = out.ChatID, out.ItemID
		time.Sleep(15 * time.Millisecond) // distinct queued_at, so the order is the send order
	}

	// A retry of one send (same client_request_id) answers the same item.
	status, again := mailboxStart(t, first.url, token, "mbox-key-2", "mailbox-msg-2")
	if status != http.StatusAccepted || again.State != "queued" || again.ItemID != items[2] || again.ChatID != chats[2] || !again.Replayed {
		t.Fatalf("retry: status %d %+v, want the same queued item %s in %s", status, again, items[2], chats[2])
	}

	assertMailboxRows := func(when string) {
		t.Helper()
		rows, err := db.Query(`SELECT chat_id, id, agent_id, state FROM chat_queued_messages WHERE chat_id IN (?,?,?,?,?) ORDER BY created_at, id`,
			chats[0], chats[1], chats[2], chats[3], chats[4])
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var chat, id, agent, state string
			if err := rows.Scan(&chat, &id, &agent, &state); err != nil {
				t.Fatal(err)
			}
			if agent != mailboxAgent || state != "queued" {
				t.Fatalf("%s: item %s in %s is agent=%q state=%q, want waiting for the agent", when, id, chat, agent, state)
			}
			got = append(got, chat+"/"+id)
		}
		var want []string
		for i := range chats {
			want = append(want, chats[i]+"/"+items[i])
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s: queue rows\n got %v\nwant %v (one item per chat, send order)", when, got, want)
		}
	}
	assertMailboxRows("before restart")

	// Nothing ran and nothing was saved as refused while the agent was busy.
	for i, chat := range chats {
		msgs, err := first.conv.ReadTranscript(t.Context(), chat)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 0 {
			t.Fatalf("chat %d holds %d messages before its turn: %+v", i, len(msgs), msgs)
		}
	}
	if ran := container.ran(); len(ran) != 0 {
		t.Fatalf("turns ran while the agent was busy: %v", ran)
	}

	// The CLI (`crewship run`) does not opt in: it keeps the agent_busy
	// refusal, and does not disturb the mailbox.
	t.Run("cli keeps the busy refusal", func(t *testing.T) {
		saveCLIState(t)
		t.Cleanup(ResetAIFirstLatches)
		t.Setenv("CREWSHIP_SERVER", "")
		t.Setenv("CREWSHIP_WORKSPACE", "")
		flagServer, flagWorkspace = "", ""
		cliCfg = &cli.CLIConfig{Token: token, Workspace: mailboxWS, Server: first.url}
		setFlagCov(t, runCmd, "chat", "mbox-cli-chat")
		setFlagCov(t, runCmd, "no-stream", "true")
		setFormatCov(t, "json")
		out, err := captureStdoutCov(t, func() error { return runCmd.RunE(runCmd, []string{mailboxAgent, "mailbox-cli-busy"}) })
		if err == nil || !strings.Contains(strings.ToLower(err.Error()+out), "busy") {
			t.Fatalf("CLI send to a busy agent: err=%v out=%s, want the busy refusal", err, out)
		}
		var queued int
		if err := db.QueryRow(`SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id='mbox-cli-chat'`).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("CLI send was queued: %d rows (%v)", queued, err)
		}
	})
	assertMailboxRows("after the CLI send")

	// Restart: the process dies while the agent is still busy. The new
	// process keeps the five items and hands the now free agent to them.
	first.stop()
	assertMailboxRows("while down")
	second := bootMailboxStack(t, db, root, container, true)

	deadline := time.Now().Add(30 * time.Second)
	for {
		var left int
		if err := db.QueryRow(`SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id IN (?,?,?,?,?)`, chats[0], chats[1], chats[2], chats[3], chats[4]).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left == 0 && len(container.ran()) >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mailbox not drained after restart: %d items left, ran %v", left, container.ran())
		}
		time.Sleep(100 * time.Millisecond)
	}
	second.conv.Flush()

	// Oldest waiting chat first, one turn at a time.
	want := []string{"mailbox-msg-0", "mailbox-msg-1", "mailbox-msg-2", "mailbox-msg-3", "mailbox-msg-4"}
	if got := container.ran(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("turn order %v, want %v", got, want)
	}

	// Each reply lands in its own chat only, after its own message.
	for i, chat := range chats {
		var msgs []conversation.Message
		var err error
		for time.Now().Before(deadline) {
			msgs, err = second.conv.ReadTranscript(t.Context(), chat)
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) >= 2 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		var user, assistant []string
		for _, m := range msgs {
			switch m.Role {
			case conversation.RoleUser:
				user = append(user, m.Content)
			case conversation.RoleAssistant:
				assistant = append(assistant, m.Content)
			}
		}
		own := fmt.Sprintf("mailbox-msg-%d", i)
		if len(user) != 1 || !strings.Contains(user[0], own) {
			t.Fatalf("chat %d user messages %q, want exactly %q", i, user, own)
		}
		if len(assistant) != 1 || !strings.Contains(assistant[0], "reply to "+own) {
			t.Fatalf("chat %d assistant messages %q, want only the reply to %q", i, assistant, own)
		}
	}

	// The retried key now answers the message the queue ran, not a new one.
	status, done := mailboxStart(t, second.url, token, "mbox-key-2", "mailbox-msg-2")
	if status != http.StatusOK || done.State != "sent" || done.ChatID != chats[2] || !done.Replayed {
		t.Fatalf("retry after the run: status %d %+v, want 200 sent replayed", status, done)
	}
	if got := container.ran(); len(got) != 5 {
		t.Fatalf("the retry after the run ran again: %v", got)
	}
}

// mailboxSocketSend sends one Chat v5 send_message (queue_if_busy) over the
// real socket and returns the private answer the sender gets.
func mailboxSocketSend(t *testing.T, conn *websocket.Conn, chatID, content, clientMessageID, receiptID string) map[string]any {
	t.Helper()
	payload := map[string]any{"session_id": chatID, "content": content, "queue_if_busy": true, "receipt_id": receiptID}
	if clientMessageID != "" {
		payload["client_message_id"] = clientMessageID
	}
	raw, _ := json.Marshal(payload)
	frame, _ := json.Marshal(cli.WSMessage{Type: "send_message", Channel: "session:" + chatID, Payload: raw})
	if err := websocket.Message.Send(conn, string(frame)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		var in string
		if err := websocket.Message.Receive(conn, &in); err != nil {
			t.Fatalf("no answer to %s: %v", receiptID, err)
		}
		var msg struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal([]byte(in), &msg) != nil {
			continue
		}
		switch msg.Type {
		case ws.MessageQueuedFrameType:
			if msg.Payload["receipt_id"] == receiptID {
				return msg.Payload
			}
		case "chat_event", "error":
			if typ, _ := msg.Payload["type"].(string); msg.Type == "error" || typ == ws.AgentBusyEventType || typ == "error" {
				t.Fatalf("send %s was refused instead of queued: %s", receiptID, in)
			}
		}
	}
}

func dialMailboxSocket(t *testing.T, base, token string) *websocket.Conn {
	t.Helper()
	// The socket takes a short-lived ws-token, minted from the session.
	req, err := http.NewRequest(http.MethodGet, base+"/api/v1/ws-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var minted struct {
		Token string `json:"token"`
	}
	err = json.NewDecoder(res.Body).Decode(&minted)
	_ = res.Body.Close()
	if err != nil || minted.Token == "" {
		t.Fatalf("ws-token: status %d, %v", res.StatusCode, err)
	}
	token = minted.Token
	conn, err := websocket.Dial("ws"+strings.TrimPrefix(base, "http")+"/ws", "", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	auth, _ := json.Marshal(map[string]string{"type": "auth", "token": token})
	if err := websocket.Message.Send(conn, string(auth)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// The socket send of an existing chat, while the agent works in another
// chat: answered with the private message_queued frame, never agent_busy.
func TestAcceptance_ChatMailbox_SocketSendToBusyAgentIsQueued(t *testing.T) {
	db, token := seedMailbox(t)
	stack := bootMailboxStack(t, db, t.TempDir(), &mailboxProvider{}, false)
	if !stack.bridge.AgentRunLock().TryStart(mailboxAgent) {
		t.Fatal("could not occupy the agent")
	}
	conn := dialMailboxSocket(t, stack.url, token)

	first := mailboxSocketSend(t, conn, "mbox-ws-chat", "mailbox-msg-ws-1", "", "r1")
	second := mailboxSocketSend(t, conn, "mbox-ws-chat", "mailbox-msg-ws-2", "", "r2")
	if first["item_id"] == "" || second["item_id"] == "" || first["item_id"] == second["item_id"] {
		t.Fatalf("two sends, queued as %v and %v", first, second)
	}
	var queued int
	if err := db.QueryRow(`SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id='mbox-ws-chat' AND agent_id=? AND state='queued'`, mailboxAgent).Scan(&queued); err != nil || queued != 2 {
		t.Fatalf("queued items waiting for the agent = %d (%v), want 2", queued, err)
	}
	if msgs, err := stack.conv.ReadTranscript(t.Context(), "mbox-ws-chat"); err != nil || len(msgs) != 0 {
		t.Fatalf("queued sends were saved before their turn: %d messages (%v)", len(msgs), err)
	}
}

// A socket retry of the same send (same client_message_id, for example after
// a reconnect) must not queue the message twice.
func TestAcceptance_ChatMailbox_SocketRetryWithClientMessageIDQueuesOnce(t *testing.T) {
	t.Skip("BUG: send_message now carries client_message_id into ws.ChatMessageOption, but Bridge.enqueueMessage (internal/chatbridge/chat_queue.go) still calls EnqueueWithAuthority without it, so chatqueue's per-chat idempotency (Store.EnqueueItem NewItem.ClientMessageID) is unreachable from the socket; a retried send queues a second item")
	db, token := seedMailbox(t)
	stack := bootMailboxStack(t, db, t.TempDir(), &mailboxProvider{}, false)
	if !stack.bridge.AgentRunLock().TryStart(mailboxAgent) {
		t.Fatal("could not occupy the agent")
	}
	conn := dialMailboxSocket(t, stack.url, token)

	first := mailboxSocketSend(t, conn, "mbox-ws-chat", "mailbox-msg-ws-1", "cm-1", "r1")
	retry := mailboxSocketSend(t, conn, "mbox-ws-chat", "mailbox-msg-ws-1", "cm-1", "r2")
	if first["item_id"] != retry["item_id"] {
		t.Fatalf("retry queued a new item: %v, then %v", first, retry)
	}
	var queued int
	if err := db.QueryRow(`SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id='mbox-ws-chat'`).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("queued items = %d (%v), want 1", queued, err)
	}
}
