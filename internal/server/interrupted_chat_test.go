package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

const interruptedRun = "msg_interrupted_chat_turn"

// restartedChatServer is a fresh server process over the database of one that
// died while a host chat turn was streaming: the turn's work item and attempt
// are open, the runtime record says running, and the journal has its start.
func restartedChatServer(t *testing.T, probe string, parked bool) (*Server, *work.Store, *[]ws.ChatEvent) {
	t.Helper()
	db := testutil.MigratedDB(t)
	logger := logging.New("error", "json", nil)
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, db.DB, `INSERT INTO users (id, email, created_at, updated_at) VALUES ('user','u@x',?,?)`, now, now)
	mustExec(t, db.DB, `INSERT INTO workspaces (id, name, slug, created_at, updated_at) VALUES ('ws','W','w',?,?)`, now, now)
	mustExec(t, db.DB, `INSERT INTO agents (id, workspace_id, name, slug, status, created_at, updated_at) VALUES ('agent','ws','Agent','agent','RUNNING',?,?)`, now, now)
	mustExec(t, db.DB, `INSERT INTO chats (id, workspace_id, agent_id, message_count, created_at, updated_at) VALUES ('chat','ws','agent',1,?,?)`, now, now)

	store := work.NewStore(db.DB)
	request := work.HostChatRequest{RunID: interruptedRun, WorkspaceID: "ws", AgentID: "agent", ChatID: "chat", UserID: "user", TriggerMessageID: "message"}
	if _, _, err := store.BeginHostChat(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"request", "started"} {
		if err := store.HostChatPhase(t.Context(), interruptedRun, phase); err != nil {
			t.Fatal(err)
		}
	}
	if parked {
		// The dispatcher of a server that kept running past the lease parks
		// the turn the way dev1 showed it: confirmed phase, no runtime end.
		mustExec(t, db.DB, `UPDATE work_attempts SET lease_expires_at='2000-01-01T00:00:00Z' WHERE run_id=?`, interruptedRun)
		out, err := store.RecoverExpiredLeases(t.Context())
		if err != nil || len(out.Reconciliation) != 1 {
			t.Fatalf("park turn: %+v %v", out, err)
		}
	}
	mustExec(t, db.DB, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id,priority)
 VALUES('start','ws','agent',strftime('%Y-%m-%dT%H:%M:%fZ','now'),'run.started','info','sidecar','started','{"chat_id":"chat"}','{}',?,'normal')`, interruptedRun)

	cfg := config.Default()
	cfg.Auth.JWTSecret = "test-secret-for-interrupted-chat-32c"
	cfg.Storage.BasePath = t.TempDir()
	container := &recoveredProbeContainer{mockContainer: &mockContainer{}, answer: probe}
	s := newServerForTest(t, cfg, logger, &Deps{DB: db.DB, State: newMockState(), Container: container})
	t.Cleanup(s.StopBackground)
	s.startedAt = time.Now()
	s.container = container
	s.orchestrator = orchestrator.New(container, s.state, s.logger)
	s.journalWriter = journal.NewWriter(db.DB, logger, journal.WriterOptions{FlushSize: 1})
	t.Cleanup(func() { _ = s.journalWriter.Close() })
	events := &[]ws.ChatEvent{}
	s.broadcastSessionEvent = func(chatID string, event ws.ChatEvent) {
		if chatID == "chat" {
			*events = append(*events, event)
		}
	}
	raw, err := json.Marshal(orchestrator.RunState{ID: interruptedRun, WorkspaceID: "ws", AgentID: "agent", AgentSlug: "agent", ContainerID: "runtime", ChatID: "chat", Status: "running", StartedAt: time.Now().Add(-time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.state.Set(t.Context(), "agent_runs", interruptedRun, raw); err != nil {
		t.Fatal(err)
	}
	return s, store, events
}

func nextChatTurn(store *work.Store, t *testing.T) error {
	_, _, err := store.BeginHostChat(t.Context(), work.HostChatRequest{RunID: "msg_next_turn", WorkspaceID: "ws", AgentID: "agent", ChatID: "chat", UserID: "user", TriggerMessageID: "next"})
	return err
}

// A restart in the middle of a chat reply used to leave the turn parked for
// reconciliation that nobody performs: the agent stayed RUNNING, the chat
// refused every message ("still finishing or recovering") and a new chat
// found the agent busy. Once the runtime is confirmed gone, boot recovery now
// closes the turn, tells the chat, and frees the session and the agent.
func TestRestartClosesInterruptedChatTurn(t *testing.T) {
	t.Parallel()
	for _, parked := range []bool{false, true} {
		t.Run(map[bool]string{false: "lease-live-at-boot", true: "parked-for-reconciliation"}[parked], func(t *testing.T) {
			t.Parallel()
			s, store, events := restartedChatServer(t, "ABSENT", parked)
			s.recoverOrphanedRuns(t.Context())

			attempt, _, err := store.HostChatAttempt(t.Context(), interruptedRun)
			if err != nil || attempt.State != work.StateCancelled {
				t.Fatalf("turn state=%s err=%v, want cancelled", attempt.State, err)
			}
			p, _, err := store.RunProjection(t.Context(), interruptedRun)
			if err != nil || !p.Ready || p.Status != "CANCELLED" {
				t.Fatalf("projection %+v %v", p, err)
			}
			if n := recoveryTerminalCount(t, s, interruptedRun); n != 1 {
				t.Fatalf("terminal journal entries=%d, want 1", n)
			}
			var status string
			if err := s.db.QueryRow(`SELECT status FROM agents WHERE id='agent'`).Scan(&status); err != nil || status != "IDLE" {
				t.Fatalf("agent status=%q err=%v, want IDLE", status, err)
			}
			msgs, err := s.convStore.Read(context.Background(), "chat", 0, 0)
			if err != nil || len(msgs) != 1 || msgs[0].Role != "system" || !strings.Contains(msgs[0].Content, "interrupted by a server restart") {
				t.Fatalf("chat turns=%+v err=%v, want one restart notice", msgs, err)
			}
			if len(*events) != 1 || (*events)[0].Type != "error" {
				t.Fatalf("live chat events=%+v, want one error", *events)
			}
			if err := nextChatTurn(store, t); err != nil {
				t.Fatalf("chat still refuses its next message: %v", err)
			}

			// A second boot neither settles again nor repeats the notice.
			s.recoverOrphanedRuns(t.Context())
			if n := recoveryTerminalCount(t, s, interruptedRun); n != 1 {
				t.Fatalf("second boot added terminal entries: %d", n)
			}
			if msgs, _ := s.convStore.Read(context.Background(), "chat", 0, 0); len(msgs) != 1 {
				t.Fatalf("second boot repeated the notice: %+v", msgs)
			}
		})
	}
}

// Absence is the only licence: a runtime that may still run keeps the turn,
// its session and its agent exactly as before (#4820).
func TestRestartKeepsChatTurnWhoseRuntimeMayLive(t *testing.T) {
	t.Parallel()
	for _, probe := range []string{"PRESENT", "NOTMUX", ""} {
		t.Run("probe-"+probe, func(t *testing.T) {
			t.Parallel()
			s, store, events := restartedChatServer(t, probe, true)
			s.recoverOrphanedRuns(t.Context())
			attempt, _, err := store.HostChatAttempt(t.Context(), interruptedRun)
			if err != nil || attempt.State != work.StateNeedsReconciliation {
				t.Fatalf("turn state=%s err=%v, want it kept", attempt.State, err)
			}
			if n := recoveryTerminalCount(t, s, interruptedRun); n != 0 {
				t.Fatalf("terminal entries=%d for a runtime that may live", n)
			}
			if len(*events) != 0 {
				t.Fatalf("announced an interruption that was not confirmed: %+v", *events)
			}
			if err := nextChatTurn(store, t); !errors.Is(err, work.ErrNoWork) {
				t.Fatalf("session released without proof: %v", err)
			}
		})
	}
}

// After a restart no run of the new process answers a chat stop. The stop now
// ends the turn the restart left behind, for the user who asked for it only.
func TestChatStopEndsTurnLeftByRestart(t *testing.T) {
	s, store, events := restartedChatServer(t, "ABSENT", true)
	s.container.(*recoveredProbeContainer).lives = true
	now := time.Now().UTC().Format(time.RFC3339)
	for _, member := range []struct{ id, role, mode string }{{"member", "MEMBER", "trusted"}, {"guest", "MEMBER", "restricted"}} {
		mustExec(t, s.db, `INSERT INTO users (id, email, created_at, updated_at) VALUES (?,?,?,?)`, member.id, member.id+"@x", now, now)
		mustExec(t, s.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
			"m-"+member.id, "ws", member.id, member.role, member.mode, now, now)
	}
	for _, user := range []string{"someone-else", "member", "guest"} {
		if stopped, _ := s.stopDetachedChat(t.Context(), user, "chat"); stopped {
			t.Fatalf("%s stopped another user's turn", user)
		}
	}
	if stopped, why := s.stopDetachedChat(t.Context(), "user", "chat"); !stopped || why != "" {
		t.Fatal("chat stop did not end the turn a restart left behind")
	}
	attempt, _, err := store.HostChatAttempt(t.Context(), interruptedRun)
	if err != nil || attempt.State != work.StateCancelled {
		t.Fatalf("turn state=%s err=%v", attempt.State, err)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM agents WHERE id='agent'`).Scan(&status); err != nil || status != "IDLE" {
		t.Fatalf("agent status=%q err=%v, want IDLE", status, err)
	}
	if len(*events) != 1 || (*events)[0].Type != "message_saved" || !isInterrupted((*events)[0].Metadata) || (*events)[0].Content != "" {
		t.Fatalf("live chat events=%+v", *events)
	}
	if err := nextChatTurn(store, t); err != nil {
		t.Fatalf("chat still refuses its next message: %v", err)
	}
	if stopped, _ := s.stopDetachedChat(t.Context(), "user", "chat"); stopped {
		t.Fatal("a second stop reported another settlement")
	}
}

// A workspace owner can free a chat whose author is away.
func TestChatStopByWorkspaceOwnerEndsTurnLeftByRestart(t *testing.T) {
	s, store, _ := restartedChatServer(t, "ABSENT", true)
	s.container.(*recoveredProbeContainer).lives = true
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, s.db, `INSERT INTO users (id, email, created_at, updated_at) VALUES ('owner','o@x',?,?)`, now, now)
	mustExec(t, s.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('m-owner','ws','owner','OWNER',?,?)`, now, now)
	if stopped, _ := s.stopDetachedChat(t.Context(), "owner", "chat"); !stopped {
		t.Fatal("workspace owner could not end the turn")
	}
	if err := nextChatTurn(store, t); err != nil {
		t.Fatalf("chat still refuses its next message: %v", err)
	}
}

// The agent had ended before the stop came: the chat is freed all the same, and
// nobody says that the stop ended it.
func TestChatStopAfterTheAgentHadEndedFreesTheChat(t *testing.T) {
	s, store, events := restartedChatServer(t, "ABSENT", true)
	if stopped, why := s.stopDetachedChat(t.Context(), "user", "chat"); stopped || why != ws.CancelReasonEnded {
		t.Fatalf("stopped = %v, %q", stopped, why)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM agents WHERE id='agent'`).Scan(&status); err != nil || status != "IDLE" {
		t.Fatalf("agent status=%q err=%v, want IDLE", status, err)
	}
	if len(*events) != 1 || (*events)[0].Content != unknownResultChatMessage {
		t.Fatalf("live chat events=%+v", *events)
	}
	if err := nextChatTurn(store, t); err != nil {
		t.Fatalf("chat still refuses its next message: %v", err)
	}
}

func TestChatStopSurvivesMissingAgentsInRecoveryBatch(t *testing.T) {
	ctx := t.Context()
	s, store, events := restartedChatServer(t, "ABSENT", true)
	s.container.(*recoveredProbeContainer).lives = true
	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{
		ID: "message", Role: conversation.RoleUser, Content: "Count to three", Timestamp: time.Now().UTC(),
	}))

	// These keys sort before the valid turn so a drain that stops on the
	// first ownership error would leave the chat parked.
	missing := []string{"absent-a", "absent-b", "absent-c"}
	for _, id := range missing {
		raw, err := json.Marshal(orchestrator.RunState{
			ID: id, AgentID: "agent-" + id, WorkspaceID: "ws",
			Status: "cancelled", StopJournalPending: true,
		})
		require.NoError(t, err)
		require.NoError(t, s.state.Set(ctx, "agent_runs", id, raw))
	}

	stopped, why := s.stopDetachedChat(ctx, "user", "chat")
	require.True(t, stopped, "stop refused: %s", why)
	require.Empty(t, why)

	checkHistory := func() {
		t.Helper()
		for _, id := range missing {
			require.True(t, pendingStop(t, s, id), "lost pending stop %s", id)
			require.Zero(t, recoveryTerminalCount(t, s, id), "published unowned stop %s", id)
		}
		require.False(t, pendingStop(t, s, interruptedRun))
		require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
		attempt, _, err := store.HostChatAttempt(ctx, interruptedRun)
		require.NoError(t, err)
		require.Equal(t, work.StateCancelled, attempt.State)

		msgs, err := s.convStore.Read(ctx, "chat", 0, 0)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Equal(t, "message", msgs[0].ID)
		require.Equal(t, conversation.RoleUser, msgs[0].Role)
		require.Equal(t, "Count to three", msgs[0].Content)
		require.Equal(t, interruptedRun, msgs[1].RunID)
		require.Equal(t, conversation.RoleAssistant, msgs[1].Role)
		require.Empty(t, msgs[1].Content)
		require.True(t, isInterrupted(msgs[1].Metadata))
		require.Len(t, *events, 1)
		require.Equal(t, "message_saved", (*events)[0].Type)
	}
	checkHistory()
	for range 2 {
		s.recoverOrphanedRuns(ctx)
		checkHistory()
	}
	require.NoError(t, nextChatTurn(store, t))
}
