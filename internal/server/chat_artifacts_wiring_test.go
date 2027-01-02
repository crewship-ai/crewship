package server

import (
	"context"
	"encoding/base64"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

// promptContainer keeps everything a run sends into its container.
type promptContainer struct {
	mockContainer
	mu   sync.Mutex
	sent strings.Builder
}

func (c *promptContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent.WriteString(strings.Join(cfg.Cmd, " ") + "\n")
	if cfg.Stdin != nil {
		stdin, err := io.ReadAll(cfg.Stdin)
		if err != nil {
			return nil, err
		}
		c.sent.Write(stdin)
	}
	return &provider.ExecResult{ExecID: "exec", Reader: io.NopCloser(strings.NewReader(""))}, nil
}

var encodedArgs = regexp.MustCompile(`[A-Za-z0-9+/]{200,}={0,2}`)

// take returns what was sent since the last call, with the arguments that travel
// base64-encoded in a file (the prompt among them) decoded.
func (c *promptContainer) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.sent.Reset()
	return encodedArgs.ReplaceAllStringFunc(c.sent.String(), func(encoded string) string {
		if plain, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			return string(plain)
		}
		return encoded
	})
}

// The server installs the check whether a run's chat worked with artifacts.
// Without it every run silently gets the ordinary memory instructions, so this
// runs the server's own orchestrator and reads the prompt it hands over.
func TestServerTellsARunOfAChatWithArtifactsToSaveMemoryOnRequest(t *testing.T) {
	cfg := config.Default()
	cfg.Auth.JWTSecret = "test-secret-for-server-routes-test-32"
	cfg.Storage.BasePath = t.TempDir()
	db, container := openTestDB(t), &promptContainer{}
	s := newServerForTest(t, cfg, quietLogger(), &Deps{Container: container, State: newMockState(), DB: db})
	t.Cleanup(s.StopBackground)
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('u','u@test.local')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('ws','W','ws')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m','ws','u','OWNER')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','ws','C','crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ag','ws','crew','A','ag')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('with','ws','ag','u'),('without','ws','ag','u')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('p','ws','p','P','u','{}')`,
		`INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES('msg','with','ag','user','x',datetime('now'),'u')`,
		`INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at) VALUES('msg','ws','u','with','p',datetime('now'))`,
		`INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id) VALUES
			('j1','ws','ag',datetime('now'),'run.started','info','orchestrator','Run started','{"chat_id":"with"}','{}','run-with'),
			('j2','ws','ag',datetime('now'),'run.started','info','orchestrator','Run started','{"chat_id":"without"}','{}','run-without')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for chat, onRequest := range map[string]bool{"with": true, "without": false} {
		t.Run(chat, func(t *testing.T) {
			container.take()
			err := s.Orchestrator().RunAgent(t.Context(), orchestrator.AgentRunRequest{
				RunID: "run-" + chat, ChatID: chat, AgentID: "ag", AgentSlug: "ag", AgentRole: "AGENT",
				WorkspaceID: "ws", CrewID: "crew", ContainerID: "container-1", CLIAdapter: "CLAUDE_CODE",
				UserMessage: "hello", TimeoutSecs: 5, MemoryEnabled: true, SkipSidecar: true, SkipConvHistory: true,
			}, func(orchestrator.AgentEvent) {})
			prompt := container.take()
			if !strings.Contains(prompt, "[MEMORY INSTRUCTIONS]") {
				t.Fatalf("no prompt reached the container: %v", err)
			}
			if got := strings.Contains(prompt, "tell the person exactly what you saved"); got != onRequest {
				t.Errorf("told to save only on request = %v, want %v", got, onRequest)
			}
			if got := strings.Contains(prompt, "Write early and often"); got == onRequest {
				t.Errorf("told to write early and often = %v, want %v", got, !onRequest)
			}
		})
	}
}
