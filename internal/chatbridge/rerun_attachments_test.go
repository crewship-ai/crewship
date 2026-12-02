package chatbridge

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

const (
	rerunAttachChat = "chat-attach"
	rerunAttachRel  = "attachments/" + rerunAttachChat + "/att-1/blue-square.png"
	rerunAttachAbs  = "/output/valid-slug/" + rerunAttachRel
	rerunAttachTurn = "I've attached a file to this message. The path is relative to your working directory:\n\n- " + rerunAttachRel
)

// execRecorder is a scripted container that records every exec (command and
// stdin), answers the Claude stream-json probe and serves attachment reads.
type execRecorder struct {
	scriptedContainer
	recMu sync.Mutex
	seen  strings.Builder
}

func (c *execRecorder) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	cmd := strings.Join(cfg.Cmd, " ")
	var stdin []byte
	if cfg.Stdin != nil {
		stdin, _ = io.ReadAll(cfg.Stdin)
		cfg.Stdin = strings.NewReader(string(stdin))
	}
	c.recMu.Lock()
	c.seen.WriteString(cmd + "\n" + string(stdin) + "\n")
	c.recMu.Unlock()
	switch {
	case strings.Contains(cmd, "read_attachment"):
		return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(base64.StdEncoding.EncodeToString([]byte("\x89PNG blue"))))}, nil
	case strings.Contains(cmd, "--input-format") && strings.Contains(cmd, "--help"):
		return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader("stream-json\n"))}, nil
	}
	return c.scriptedContainer.Exec(ctx, cfg)
}

func (c *execRecorder) text() string {
	c.recMu.Lock()
	defer c.recMu.Unlock()
	return c.seen.String()
}

// about keeps the recorded lines that mention attachments or the agent CLI,
// so a failure shows what matters.
func about(seen string) string {
	var out []string
	for _, line := range strings.Split(seen, "\n") {
		if strings.Contains(line, "attach") || strings.Contains(line, "codex") || strings.Contains(line, "opencode") || strings.Contains(line, "claude ") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// rerunAttachmentBridge is a chat whose last turn is an image the person sent
// with the Chat v5 opt-in (it recorded its file) and the agent's answer.
func rerunAttachmentBridge(t *testing.T, adapter string) (*Bridge, *conversation.Store, *execRecorder) {
	t.Helper()
	d := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('user-1','u1@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws-1','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew-1','ws-1','Crew','ops')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-1','ws-1','crew-1','Agent','valid-slug')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('` + rerunAttachChat + `','ws-1','agent-1','user-1','CHAT','UI')`,
		`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, created_at)
		 VALUES ('att-1','ws-1','chat','` + rerunAttachChat + `','blue-square.png','image/png',9,'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','crew-1/valid-slug/` + rerunAttachRel + `','stored',datetime('now'))`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	dir := t.TempDir()
	logger := slog.Default()
	store := conversation.NewStore(dir, logger)
	ctr := &execRecorder{scriptedContainer: scriptedContainer{agentOutput: claudeSuccessOutput(0)}}
	orch := orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger)
	orch.SetConversationStore(store)
	info := baseInfo()
	info.CLIAdapter = adapter
	grant := func(provider, env, value string) {
		info.LLMProvider = provider
		info.Credentials = []orchestrator.Credential{{
			ID: "cred-" + provider, EnvVarName: env, PlainValue: value, Type: "API_KEY", Provider: provider,
			AgentIDs: []string{info.AgentID}, AgentGrants: map[string]string{info.AgentID: ""},
		}}
	}
	switch adapter {
	case "OPENCODE":
		grant("ANTHROPIC", "ANTHROPIC_API_KEY", "sk-ant-api03-x")
		info.LLMModel = "claude-haiku-4-5"
	case "CODEX_CLI":
		grant("OPENAI", "OPENAI_API_KEY", "sk-proj-x")
		info.LLMModel = "gpt-5"
	}
	b := New(orch, ctr, store, logcollector.NewWriter(dir, logger), &capResolver{info: info}, BridgeConfig{}, logger)
	b.SetAttachmentLookup(chatqueue.NewAttachmentLookup(d.DB))
	ctx := context.Background()
	now := time.Now().UTC()
	if err := store.Append(ctx, rerunAttachChat, conversation.Message{
		ID: "u-1", Role: conversation.RoleUser, Content: rerunAttachTurn, AuthorUserID: "user-1", Timestamp: now,
		Metadata: map[string]any{"attachments": []any{map[string]any{"id": "att-1", "filename": "blue-square.png", "path": rerunAttachRel}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, rerunAttachChat, conversation.Message{
		ID: "a-1", Role: conversation.RoleAssistant, Content: "Blue.", RunID: "run-1", AgentID: "agent-1", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	return b, store, ctr
}

func lastUserContent(t *testing.T, store *conversation.Store) string {
	t.Helper()
	msgs, err := store.Read(context.Background(), rerunAttachChat, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	content := ""
	for _, m := range msgs {
		if m.Role == conversation.RoleUser {
			content = m.Content
		}
	}
	return content
}

// Edit last of an image message, with the edit naming no files (a client that
// sends only the typed text) and no native opt-in on the rerun request: the
// replayed turn keeps the image, the saved edit records it, Claude Code gets
// it as a native block, and the path the agent is told is absolute.
func TestRerun_EditLastKeepsAttachmentsClaude(t *testing.T) {
	b, store, ctr := rerunAttachmentBridge(t, "CLAUDE_CODE")
	_, _, _ = doRerun(t, b, rerunAttachChat, "what colour is it really?", ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: "u-1"})
	saved := lastUserContent(t, store)
	if !strings.HasPrefix(saved, "what colour is it really?\n\n") || !strings.HasSuffix(saved, "- "+rerunAttachRel) {
		t.Fatalf("edited message lost its file: %q", saved)
	}
	seen := ctr.text()
	if !strings.Contains(seen, "read_attachment "+rerunAttachAbs) {
		t.Fatalf("the image was not read for a native block:\n%s", about(seen))
	}
	if !strings.Contains(seen, "--input-format stream-json") {
		t.Fatalf("Claude Code did not get the image natively:\n%s", about(seen))
	}
	assertAbsoluteAttachmentPrompt(t, seen)
}

// Answer again replays the saved message with its image natively.
func TestRerun_AnswerAgainKeepsAttachmentsClaude(t *testing.T) {
	b, _, ctr := rerunAttachmentBridge(t, "CLAUDE_CODE")
	_, _, _ = doRerun(t, b, rerunAttachChat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: "a-1"})
	seen := ctr.text()
	if !strings.Contains(seen, "read_attachment "+rerunAttachAbs) || !strings.Contains(seen, "--input-format stream-json") {
		t.Fatalf("answer again did not send the image natively:\n%s", about(seen))
	}
	assertAbsoluteAttachmentPrompt(t, seen)
}

// Codex and OpenCode reruns keep the file too: OpenCode as --file, both with
// the absolute path in the turn.
func TestRerun_EditLastKeepsAttachmentsCodexOpenCode(t *testing.T) {
	for _, adapter := range []string{"CODEX_CLI", "OPENCODE"} {
		t.Run(adapter, func(t *testing.T) {
			b, store, ctr := rerunAttachmentBridge(t, adapter)
			_, rec, err := doRerun(t, b, rerunAttachChat, "and now?", ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: "u-1"})
			t.Logf("rerun: err=%v error event=%v", err, rec.last("error"))
			if saved := lastUserContent(t, store); !strings.HasSuffix(saved, "- "+rerunAttachRel) {
				t.Fatalf("edited message lost its file: %q", saved)
			}
			seen := ctr.text()
			if adapter == "OPENCODE" && !strings.Contains(seen, "--file "+rerunAttachAbs) {
				t.Fatalf("OpenCode did not get the file:\n%s", about(seen))
			}
			assertAbsoluteAttachmentPrompt(t, seen)
		})
	}
}

func assertAbsoluteAttachmentPrompt(t *testing.T, seen string) {
	t.Helper()
	if !strings.Contains(seen, "- "+rerunAttachAbs) {
		t.Fatalf("the turn does not name the file by its absolute path:\n%s", about(seen))
	}
	if strings.Contains(seen, "The path is relative to your working directory") {
		t.Fatalf("the agent was told a relative path that does not resolve from its run directory:\n%s", about(seen))
	}
}

func TestAgentTurnContent(t *testing.T) {
	page := "\n\n[Page context]"
	cases := []struct{ name, content, original, want string }{
		{"no files", "hello", "hello", "hello"},
		{"one file", "hi\n\n" + rerunAttachTurn, "hi\n\n" + rerunAttachTurn, "hi\n\nI've attached a file to this message. Its full path:\n\n- " + rerunAttachAbs},
		{"file only, page after", rerunAttachTurn + page, rerunAttachTurn, "I've attached a file to this message. Its full path:\n\n- " + rerunAttachAbs + page},
	}
	for _, c := range cases {
		if got := agentTurnContent(c.content, c.original, "valid-slug"); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if got := agentTurnContent(rerunAttachTurn, rerunAttachTurn, "../x"); got != rerunAttachTurn {
		t.Errorf("unsafe slug rewrote the turn: %q", got)
	}
}

func TestKeepAttachmentBlock(t *testing.T) {
	if got := keepAttachmentBlock("new words", "old\n\n"+rerunAttachTurn); got != "new words\n\n"+rerunAttachTurn {
		t.Errorf("edit without files: %q", got)
	}
	own := "mine\n\nI've attached a file to this message. The path is relative to your working directory:\n\n- attachments/" + rerunAttachChat + "/att-2/x.png"
	if got := keepAttachmentBlock(own, rerunAttachTurn); got != own {
		t.Errorf("edit naming its own files was changed: %q", got)
	}
	if got := keepAttachmentBlock("plain", "plain before"); got != "plain" {
		t.Errorf("message without files changed: %q", got)
	}
}
