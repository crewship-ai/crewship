package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

const (
	splitSecret = "zebra-lantern-42"
	claudeDone  = `{"type":"result","subtype":"success","is_error":false,"num_turns":1}` + "\n"
)

func claudeDelta(text string) string {
	return `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + text + `"}}}` + "\n"
}

func claudeTool(id, input, result string) string {
	return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"` + input + `"}}]}}` + "\n" +
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"` + result + `"}]}}` + "\n"
}

// grantSecret gives the agent of c one stored secret.
func grantSecret(t *testing.T, c retainedChat, envelope string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, c.s.db, `INSERT INTO users(id,email,full_name) VALUES('user','user@example.com','User')`)
	mustExec(t, c.s.db, `INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,created_by,created_at,updated_at) VALUES('cred','retained-ws','CUSTOM',?,'SECRET','NONE','user',?,?)`, envelope, now, now)
	mustExec(t, c.s.db, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant','retained-agent','cred','CUSTOM')`)
}

// startedWith records the secrets the run of c had at its start.
func (c *retainedChat) startedWith(t *testing.T, secrets ...string) {
	t.Helper()
	var credentials []orchestrator.Credential
	for _, value := range secrets {
		credentials = append(credentials, orchestrator.Credential{PlainValue: value})
	}
	c.run.Output.Secrets = orchestrator.ProveRunSecrets(orchestrator.AgentRunRequest{RunID: c.run.ID, Credentials: credentials})
	c.saveRun(t)
}

func (c retainedChat) saveRun(t *testing.T) {
	t.Helper()
	raw, err := json.Marshal(c.run)
	require.NoError(t, err)
	require.NoError(t, c.s.state.Set(t.Context(), "agent_runs", c.run.ID, raw))
}

// stored returns everything recovery keeps besides the captured lines.
func (c retainedChat) stored(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal([]any{c.replies(t), *c.events})
	require.NoError(t, err)
	var result, terminal string
	require.NoError(t, c.s.db.QueryRow(`SELECT COALESCE(run_result_json,'') FROM work_attempts WHERE run_id=?`, c.run.ID).Scan(&result))
	require.NoError(t, c.s.db.QueryRow(`SELECT COALESCE(group_concat(payload),'') FROM journal_entries WHERE trace_id=? AND entry_type LIKE 'run.%'`, c.run.ID).Scan(&terminal))
	return string(raw) + result + terminal
}

func TestRetainedReplyIsShownOnlyWithAllSecretsOfTheRun(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	good, err := encryption.Encrypt(splitSecret)
	require.NoError(t, err)
	other, err := encryption.Encrypt("totally-other-99")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, envelope, change string
		shown                  bool
	}{
		{"unchanged", good, "", true},
		{"unreadable", good[:len(good)-4] + "AAAA", "", false},
		{"rotated", other, "", false},
		{"revoked", good, `UPDATE credentials SET status='REVOKED'`, false},
		{"deleted", good, `UPDATE credentials SET deleted_at='2026-01-01T00:00:00Z'`, false},
		{"grant removed", good, `DELETE FROM agent_credentials`, false},
		{"lease expired", good, `UPDATE agent_credentials SET expires_at='2026-01-01T00:00:00Z'`, false},
		{"other workspace", good, `INSERT INTO workspaces(id,name,slug) VALUES('foreign','F','foreign'); DROP TRIGGER IF EXISTS trg_agent_credentials_workspace_check; UPDATE credentials SET workspace_id='foreign'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetainedChat(t, "CLAUDE_CODE", claudeTool("t1", "ls", "file.txt")+claudeDelta("It is zebra-")+claudeDelta("lantern-42, done")+claudeDone, 0, "exited")
			grantSecret(t, c, tc.envelope)
			if tc.change != "" {
				mustExec(t, c.s.db, tc.change)
			}
			c.startedWith(t, splitSecret)
			require.NoError(t, c.s.flushRetainedOutput(t.Context()))
			stored := c.stored(t)
			require.NotContains(t, stored, splitSecret)
			require.Equal(t, tc.shown, strings.Contains(stored, "It is "))
			require.Equal(t, tc.shown, strings.Contains(stored, "file.txt"))
			require.Equal(t, !tc.shown, strings.Contains(stored, "cannot be shown safely"))
			require.Len(t, c.replies(t), 1)
			require.NoError(t, c.nextTurn(t), "the chat is free either way")
		})
	}
}

// A run that an older server started says nothing about its secrets.
func TestRetainedReplyOfUnprovenRunIsWithheld(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.run.Output.Secrets = nil
	c.saveRun(t)
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	stored := c.stored(t)
	require.NotContains(t, stored, "late answer")
	require.Contains(t, stored, "cannot be shown safely")
	require.NoError(t, c.nextTurn(t))
}

// The pieces arrive in separate events, so no single one holds the secret. The
// joined answer, and anyone who reads the parts in a row, would.
func TestRetainedReplySecretSplitAcrossEvents(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	envelope, err := encryption.Encrypt(splitSecret)
	require.NoError(t, err)
	for _, tc := range []struct{ name, output string }{
		{"text around a tool", claudeDelta("zebra-") + claudeTool("t1", "ls", "ok") + claudeDelta("lantern-42") + claudeDone},
		{"tool results", claudeTool("t1", "a", "zebra-") + claudeTool("t2", "b", "lantern-42") + claudeDelta("done") + claudeDone},
		{"tool inputs", claudeTool("t1", "zebra-", "ok") + claudeTool("t2", "lantern-42", "ok") + claudeDelta("done") + claudeDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetainedChat(t, "CLAUDE_CODE", tc.output, 0, "exited")
			grantSecret(t, c, envelope)
			c.startedWith(t, splitSecret)
			require.NoError(t, c.s.flushRetainedOutput(t.Context()))
			stored := c.stored(t)
			require.NotContains(t, stored, splitSecret)
			require.NotContains(t, stored, "zebra-")
			require.NotContains(t, stored, "lantern-42")
			require.NoError(t, c.nextTurn(t))
		})
	}
}

// What the observer had saved was masked with the secrets of the run.
func TestWithheldReplyKeepsSavedFragment(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.run.Output.Secrets = nil
	c.saveRun(t)
	require.NoError(t, c.s.convStore.Append(t.Context(), "chat", conversation.Message{ID: "partial", RunID: c.run.ID, Role: conversation.RoleAssistant, Content: "late"}))
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	replies := c.replies(t)
	require.Len(t, replies, 2)
	require.Equal(t, "late", replies[0].Content)
	require.Contains(t, replies[1].Content, "cannot be shown safely")
}

func TestRetainedReplyOfStoppedRun(t *testing.T) {
	for _, tc := range []struct {
		name, output, state, status, content string
		code                                 int
	}{
		{"partial", codexLateAnswer, "", "CANCELLED", "late answer", 143},
		{"silent", "", "", "CANCELLED", "", 143},
		{"finished first", codexLateAnswer + codexTurnEnd, "", "COMPLETED", "late answer", 0},
		{"stop was refused", codexLateAnswer, orchestrator.StopStateRefused, "FAILED", "late answer", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetainedChat(t, "CODEX_CLI", tc.output, tc.code, "exited")
			c.run.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, At: time.Now().UTC(), State: tc.state}
			c.saveRun(t)
			require.NoError(t, c.s.flushRetainedOutput(t.Context()))
			var status string
			require.NoError(t, c.s.db.QueryRow(`SELECT run_status FROM work_attempts WHERE run_id=?`, c.run.ID).Scan(&status))
			require.Equal(t, tc.status, status)
			replies := c.replies(t)
			require.Len(t, replies, 1)
			require.Equal(t, conversation.RoleAssistant, replies[0].Role)
			require.Equal(t, tc.content, replies[0].Content)
			require.Equal(t, tc.status == "CANCELLED", isInterrupted(replies[0].Metadata))
			require.Equal(t, tc.status == "FAILED", failureText(replies[0]) != "")
			require.Len(t, *c.events, 1)
			if tc.status == "CANCELLED" {
				require.Equal(t, chatbridge.MessageSavedEventType, (*c.events)[0].Type)
				require.Equal(t, true, (*c.events)[0].Metadata.(map[string]any)[chatbridge.InterruptedMetadataKey])
			}
			require.NoError(t, c.nextTurn(t))
		})
	}
}

// recoveredBy puts a live container behind c, as after a server restart.
func (c retainedChat) recoveredBy(t *testing.T, p *recoveredProbeContainer) {
	t.Helper()
	c.s.container = p
	mustExec(t, c.s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,trace_id) VALUES('started','retained-ws','retained-agent','2026-12-31T00:00:00.000Z','run.started','info','system','started','{"chat_id":"chat"}','msg_late')`)
	c.s.orchestrator = orchestrator.New(p, c.s.state, c.s.logger)
	c.s.orchestrator.SetHostOutputRoot(filepath.Dir(filepath.Dir(c.run.Output.Directory)))
}

func (c retainedChat) sweep(t *testing.T) error {
	t.Helper()
	c.s.reconcileRecoveredRuntimes(t.Context())
	err := c.s.flushRetainedOutput(t.Context())
	require.NoError(t, c.s.flushRecoveredStops(t.Context()))
	return err
}

// The reply was complete before the person pressed Stop.
func TestStopAfterRestartKeepsFinishedReply(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.recoveredBy(t, &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", answer: "ABSENT"})
	stopped, reason := c.s.stopDetachedChat(t.Context(), "user", "chat")
	require.False(t, stopped)
	require.Equal(t, ws.CancelReasonEnded, reason)
	require.NoError(t, c.nextTurn(t))
	for range 2 {
		require.NoError(t, c.sweep(t))
	}
	replies := c.replies(t)
	require.Len(t, replies, 1)
	require.Equal(t, "late answer", replies[0].Content)
	require.Len(t, *c.events, 1)
	var status string
	require.NoError(t, c.s.db.QueryRow(`SELECT run_status FROM work_attempts WHERE run_id=?`, c.run.ID).Scan(&status))
	require.Equal(t, "COMPLETED", status)
}

// A transcript that cannot be written holds the chat; Stop frees it.
func TestStopFreesChatWithUnwritableTranscript(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.recoveredBy(t, &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", answer: "ABSENT"})
	good := c.s.convStore
	c.s.convStore = nil
	require.Error(t, c.sweep(t))
	require.Error(t, c.nextTurn(t))
	_, _ = c.s.stopDetachedChat(t.Context(), "user", "chat")
	c.s.convStore = good
	require.NoError(t, c.nextTurn(t))
}

// The server died between the saved reply and its count.
func TestRetainedReplyCountSurvivesCrash(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	require.NoError(t, c.s.convStore.Append(t.Context(), "chat", conversation.Message{ID: "msg_recovery_" + c.run.ID, RunID: c.run.ID, Role: conversation.RoleAssistant, Content: "late answer"}))
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	require.Len(t, c.replies(t), 1)
	require.Equal(t, 2, c.messageCount(t), "the question and the reply")
}

// The stop wins when the turn cannot be settled from its capture in time. The
// reply may be saved by then, and is not followed by a second notice.
func TestStopAfterSavedReplyAddsNoSecondNotice(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.recoveredBy(t, &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", answer: "ABSENT"})
	mustExec(t, c.s.db, `CREATE TRIGGER refuse_settlement BEFORE UPDATE OF run_status ON work_attempts WHEN NEW.run_status='COMPLETED' BEGIN SELECT RAISE(ABORT,'refused'); END`)
	_, _ = c.s.stopDetachedChat(t.Context(), "user", "chat")
	require.NoError(t, c.nextTurn(t))
	replies := c.replies(t)
	require.Len(t, replies, 1)
	require.Equal(t, "late answer", replies[0].Content)
	require.Len(t, *c.events, 1)
}

// A sweep may hold the lock for its whole time limit, which is longer than a
// stop may take to settle one reply.
func TestStopWaitsForARunningSweep(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.recoveredBy(t, &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", answer: "ABSENT"})
	c.s.retainedOutputMu.Lock()
	time.AfterFunc(4500*time.Millisecond, c.s.retainedOutputMu.Unlock)
	_, reason := c.s.stopDetachedChat(t.Context(), "user", "chat")
	require.Equal(t, ws.CancelReasonEnded, reason)
	replies := c.replies(t)
	require.Len(t, replies, 1)
	require.Equal(t, "late answer", replies[0].Content)
}

// The order of a map must not decide whether a split secret is seen.
func TestStringLeavesFollowTheKeys(t *testing.T) {
	input := map[string]any{"input": map[string]any{"b": "2", "a": "1", "d": map[string]any{"z": "5", "y": "4"}, "c": []any{"3"}}}
	for range 50 {
		require.Equal(t, []string{"1", "2", "3", "4", "5"}, stringLeaves(input))
	}
}

// The status goes on to people who look into an agent's problems.
func TestAgentStatusOmitsSecretProof(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer, 0, "exited")
	c.run.Output.Secrets = &orchestrator.RunSecretProof{KeyVersion: "v1", Marks: []string{"a-mark"}}
	c.saveRun(t)
	out := httptest.NewRecorder()
	c.s.ipcMux.ServeHTTP(out, httptest.NewRequest("GET", "/agents/retained-agent/status", nil))
	require.Equal(t, 200, out.Code)
	require.Contains(t, out.Body.String(), c.run.ID)
	require.NotContains(t, out.Body.String(), "a-mark")
	require.NotContains(t, out.Body.String(), "key_version")
	raw, err := c.s.state.Get(t.Context(), "agent_runs", c.run.ID)
	require.NoError(t, err)
	require.Contains(t, string(raw), "a-mark", "the record keeps it")
}

func TestStopOfAWorkingAgentDoesNotWaitForASweep(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.recoveredBy(t, &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", answer: "ABSENT"})
	require.NoError(t, os.RemoveAll(c.run.Output.Directory)) // nothing complete is there
	c.s.retainedOutputMu.Lock()
	defer c.s.retainedOutputMu.Unlock()
	began := time.Now()
	require.False(t, c.s.settleFinishedCapture(t.Context(), c.run.ID))
	require.Less(t, time.Since(began), 2*time.Second)
}

// The sweep that the stop waited for has saved the reply itself.
func TestStopAfterASweepSettledTheReply(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	c.recoveredBy(t, &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", answer: "ABSENT"})
	run, snapshot, ok := c.s.finishedCapture(t.Context(), c.run.ID)
	require.True(t, ok)
	c.s.retainedOutputMu.Lock()
	settled := make(chan error, 1)
	time.AfterFunc(200*time.Millisecond, func() {
		settled <- c.s.completeRetainedOutput(context.Background(), run, snapshot)
		c.s.retainedOutputMu.Unlock()
	})
	require.True(t, c.s.settleFinishedCapture(t.Context(), c.run.ID))
	require.NoError(t, <-settled)
	require.Len(t, c.replies(t), 1)
	require.Len(t, *c.events, 1)
}
