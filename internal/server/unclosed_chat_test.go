package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// crewLookupContainer also answers which container a crew has.
type crewLookupContainer struct {
	*recoveredProbeContainer
	found string
}

func (c *crewLookupContainer) FindCrewContainer(context.Context, string, string) (string, bool, error) {
	return c.found, c.found != "", nil
}

// slotHandler is a chat handler that may still hold the chat's run slot.
type slotHandler struct{ busy bool }

func (h *slotHandler) HandleChatMessage(context.Context, string, string, string, func(ws.ChatEvent), ...ws.ChatMessageOption) error {
	return nil
}
func (h *slotHandler) ChatTurnActive(string) bool { return h.busy }

// unclosedChat is a running server whose turn was parked with the given record.
// A nil edit leaves no record at all.
func unclosedChat(t *testing.T, phase string, edit func(*orchestrator.RunState)) (*Server, *work.Store, *crewLookupContainer) {
	t.Helper()
	s, store, _ := restartedChatServer(t, "ABSENT", true)
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, s.db, `INSERT INTO crews (id,workspace_id,name,slug,created_at,updated_at) VALUES ('crew','ws','Crew','crew',?,'2026-01-01T00:00:00Z')`, now)
	mustExec(t, s.db, `UPDATE agents SET crew_id='crew' WHERE id='agent'`)
	mustExec(t, s.db, `UPDATE work_items SET crew_id='crew'`)
	mustExec(t, s.db, `UPDATE work_attempts SET runtime_phase=? WHERE run_id=?`, phase, interruptedRun)
	container := &crewLookupContainer{recoveredProbeContainer: s.container.(*recoveredProbeContainer), found: "runtime"}
	s.container = container
	if edit == nil {
		delete(s.state.(*mockState).data["agent_runs"], interruptedRun) // its Delete does nothing
		return s, store, container
	}
	setRunRecord(t, s, func(r *orchestrator.RunState) { r.CrewID = "crew"; edit(r) })
	return s, store, container
}

func setRunRecord(t *testing.T, s *Server, edit func(*orchestrator.RunState)) {
	t.Helper()
	raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
	require.NoError(t, err)
	var run orchestrator.RunState
	require.NoError(t, json.Unmarshal(raw, &run))
	edit(&run)
	raw, err = json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, raw))
}

// recoveryPass is what the running server does every 30 seconds.
func recoveryPass(t *testing.T, s *Server) {
	t.Helper()
	require.NoError(t, s.closeUnclosedTurns(t.Context()))
	s.reconcileRecoveredRuntimes(t.Context())
	require.NoError(t, s.flushRecoveredStops(t.Context()))
}

func chatTexts(t *testing.T, s *Server) (texts []string) {
	t.Helper()
	msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
	require.NoError(t, err)
	for _, m := range msgs {
		texts = append(texts, m.Content)
	}
	return texts
}

var wholeReply = conversation.Message{ID: "reply", RunID: interruptedRun, Role: conversation.RoleAssistant, Content: "done"}

// Every state the record of an open turn can be in has somebody who frees the
// chat. A record that proves the end of the agent frees it at once. Any other
// waits for the container, or for a Stop that proves that end.
func TestEveryUnclosedChatTurnIsFreed(t *testing.T) {
	t.Parallel()
	status := func(status, exec string) func(*orchestrator.RunState) {
		return func(r *orchestrator.RunState) { r.Status, r.ExecID = status, exec }
	}
	for _, tc := range []struct {
		name, phase string
		edit        func(*orchestrator.RunState)
		corrupt     string
		reply       bool
		atOnce      bool
		status      string
		stopped     bool
		noName      bool // nobody knows the name the agent had, so only the end of its container counts
	}{
		{name: "completed with reply", phase: "confirmed", edit: status("completed", "exec"), reply: true, atOnce: true, status: "COMPLETED"},
		{name: "completed without reply", phase: "confirmed", edit: status("completed", "exec"), atOnce: true, status: "FAILED"},
		{name: "cancelled", phase: "confirmed", edit: func(r *orchestrator.RunState) {
			r.Status, r.ExecID = "cancelled", "exec"
			r.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin}
		}, atOnce: true, status: "CANCELLED", stopped: true},
		{name: "cancelled, request not stored", phase: "confirmed", edit: status("cancelled", "exec"), atOnce: true, status: "CANCELLED", stopped: true},
		{name: "error", phase: "confirmed", edit: status("error", "exec"), status: "FAILED"},
		{name: "error without exec id", phase: "requested", edit: status("error", ""), status: "FAILED"},
		{name: "error, start not confirmed", phase: "requested", edit: status("error", "exec"), status: "FAILED"},
		{name: "running, lost by this server", phase: "confirmed", edit: status("running", "exec"), status: "FAILED"},
		{name: "running without container", phase: "confirmed", edit: func(r *orchestrator.RunState) { r.ContainerID = "" }, status: "FAILED"},
		{name: "running without agent slug", phase: "confirmed", edit: func(r *orchestrator.RunState) { r.AgentSlug = "" }, status: "FAILED", noName: true},
		{name: "no record", phase: "confirmed", status: "FAILED", noName: true},
		{name: "unreadable record", phase: "confirmed", corrupt: `{"id":7,"agent_id":"agent"`, status: "FAILED", noName: true},
	} {
		// The ledger opens a turn before the journal records its start, so a
		// server can die, or fail to write it, in between.
		for _, started := range []bool{true, false} {
			name := tc.name
			if !started {
				name += ", start not recorded"
			}
			start := func(t *testing.T) (*Server, *work.Store, *crewLookupContainer) {
				s, store, container := unclosedChat(t, tc.phase, tc.edit)
				if !started {
					mustExec(t, s.db, `DELETE FROM journal_entries WHERE id='start'`)
				}
				if tc.corrupt != "" {
					require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, []byte(tc.corrupt)))
				}
				if tc.reply {
					appendTurn(t, s, wholeReply)
				}
				require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
				return s, store, container
			}
			closed := func(t *testing.T, s *Server, store *work.Store) {
				p, _, err := store.RunProjection(t.Context(), interruptedRun)
				require.NoError(t, err)
				require.True(t, p.Ready)
				require.Equal(t, tc.status, p.Status)
				texts := chatTexts(t, s)
				if tc.reply || tc.stopped {
					require.NotContains(t, texts, unknownResultChatMessage)
				} else {
					require.Contains(t, texts, unknownResultChatMessage)
				}
				recoveryPass(t, s)
				require.Equal(t, texts, chatTexts(t, s), "a second pass adds nothing")
				if tc.status != "COMPLETED" {
					require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
					// The history has to say the same, or its projection never ends.
					want := "run." + strings.ToLower(tc.status)
					if !started {
						want = "run.recovered_stop"
					}
					var entry string
					require.NoError(t, s.db.QueryRow(`SELECT entry_type FROM journal_entries WHERE id=?`, "recovered-stop:"+interruptedRun).Scan(&entry))
					require.Equal(t, want, entry)
				}
				require.NotEqual(t, chatrunstate.Running, chatStateOf(t, s, false).Status)
				require.NoError(t, nextChatTurn(store, t))
			}
			t.Run(name+"/recovery", func(t *testing.T) {
				t.Parallel()
				s, store, container := start(t)
				recoveryPass(t, s)
				if !tc.atOnce {
					require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork, "the container still runs")
					container.state = "stopped"
					recoveryPass(t, s)
				}
				closed(t, s, store)
			})
			t.Run(name+"/restart", func(t *testing.T) {
				t.Parallel()
				s, store, container := start(t)
				container.state = "stopped"
				s.recoverOrphanedRuns(t.Context())
				recoveryPass(t, s)
				require.NoError(t, nextChatTurn(store, t))
			})
			t.Run(name+"/Stop", func(t *testing.T) {
				t.Parallel()
				s, store, container := start(t)
				if tc.noName {
					stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
					require.False(t, stopped)
					require.Equal(t, ws.CancelReasonUnconfirmed, reason)
					require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
					container.state = "stopped"
				}
				stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
				require.Equal(t, tc.stopped, stopped)
				if !tc.stopped {
					require.Equal(t, ws.CancelReasonEnded, reason)
				}
				closed(t, s, store)
			})
			if !tc.atOnce {
				t.Run(name+"/Stop without proof", func(t *testing.T) {
					t.Parallel()
					s, store, container := start(t)
					container.err = errors.New("unavailable")
					stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
					require.False(t, stopped)
					require.Equal(t, ws.CancelReasonUnconfirmed, reason)
					require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
				})
			}
		}
	}
}

// The container of a crew that has none any more took the agent with it.
func TestUnrecordedTurnOfARemovedContainerIsFreed(t *testing.T) {
	s, store, container := unclosedChat(t, "confirmed", nil)
	container.found, container.state = "", "stopped"
	recoveryPass(t, s)
	require.NoError(t, nextChatTurn(store, t))
}

// The reply of a finished run is saved, and its turn closed, after the run has
// ended, and by then the lease may have expired. Nobody may close the turn in
// between: only the chat's run slot says that somebody still does.
func TestTurnThatIsBeingFinishedIsLeftAlone(t *testing.T) {
	s, store, _ := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
	slot := &slotHandler{busy: true}
	s.SetChatHandler(slot)
	recoveryPass(t, s)
	stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
	require.False(t, stopped)
	require.Equal(t, ws.CancelReasonUnconfirmed, reason)
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	require.Empty(t, chatTexts(t, s))
	appendTurn(t, s, wholeReply)
	slot.busy = false
	recoveryPass(t, s)
	require.Equal(t, []string{"done"}, chatTexts(t, s))
	require.NoError(t, nextChatTurn(store, t))
}

// A turn that is not over may be one this process is about to finish.
func TestRunningTurnIsNotClosedWithoutARestart(t *testing.T) {
	s, store, _ := restartedChatServer(t, "ABSENT", false)
	setRunRecord(t, s, func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
	recoveryPass(t, s)
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	require.NoError(t, s.inheritOpenChats(t.Context()))
	recoveryPass(t, s)
	require.NoError(t, nextChatTurn(store, t))
}

// The outcome the finished run reports and the one recovery records can come in
// either order. The first one stays.
func TestLateOutcomeChangesNothing(t *testing.T) {
	t.Parallel()
	exit := 0
	late := work.HostChatResult{Status: "COMPLETED", ObservedExit: &exit}
	for _, reply := range []bool{true, false} {
		for _, recoveryFirst := range []bool{true, false} {
			t.Run(map[bool]string{true: "reply", false: "no reply"}[reply]+"/"+map[bool]string{true: "recovery first", false: "outcome first"}[recoveryFirst], func(t *testing.T) {
				t.Parallel()
				s, store, _ := restartedChatServer(t, "ABSENT", false)
				setRunRecord(t, s, func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
				require.NoError(t, s.inheritOpenChats(t.Context()))
				if reply {
					appendTurn(t, s, wholeReply)
				}
				want := "COMPLETED"
				if recoveryFirst {
					recoveryPass(t, s)
					if !reply {
						want = "FAILED"
					}
					require.NoError(t, store.FinishHostChat(t.Context(), interruptedRun, late))
				} else {
					require.NoError(t, store.FinishHostChat(t.Context(), interruptedRun, late))
				}
				texts := chatTexts(t, s)
				recoveryPass(t, s)
				require.Equal(t, texts, chatTexts(t, s))
				p, _, err := store.RunProjection(t.Context(), interruptedRun)
				require.NoError(t, err)
				require.Equal(t, want, p.Status)
				require.NoError(t, nextChatTurn(store, t))
			})
		}
	}
}

// A protected run keeps its output in a capture. Only that settles its turn,
// with its own time and result, also when the reply is saved already.
func TestCapturedRunIsLeftToItsCapture(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"completed", "cancelled", "error", "running"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s, store, _ := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) {
				r.Status, r.ExecID = status, "exec"
				r.Output = &orchestrator.RunOutputState{Version: 2, Directory: "/runs/output"}
			})
			appendTurn(t, s, wholeReply)
			before, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
			require.NoError(t, err)
			require.NoError(t, s.closeUnclosedTurns(t.Context()))
			require.Equal(t, turnStillOpen, s.endUnclosedTurn(t.Context(), interruptedRun))
			after, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(after))
			require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			require.Equal(t, []string{"done"}, chatTexts(t, s))
		})
	}
}

// breakTranscript makes the chat unreadable and returns what repairs it.
func breakTranscript(t *testing.T, s *Server) (repair func()) {
	t.Helper()
	var file string
	require.NoError(t, filepath.WalkDir(s.cfg.Storage.BasePath, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "chat.jsonl" {
			file = path
		}
		return err
	}))
	require.NotEmpty(t, file)
	require.NoError(t, os.Rename(file, file+".kept"))
	require.NoError(t, os.Mkdir(file, 0o755))
	_, err := s.convStore.ReadTail(t.Context(), "chat", 10)
	require.Error(t, err)
	return func() {
		require.NoError(t, os.Remove(file))
		require.NoError(t, os.Rename(file+".kept", file))
	}
}

// A chat that cannot be read right now does not prove that its reply is missing.
func TestUnreadableChatDelaysItsClosing(t *testing.T) {
	t.Run("finished run", func(t *testing.T) {
		s, store, _ := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
		appendTurn(t, s, wholeReply)
		repair := breakTranscript(t, s)
		err := s.closeUnclosedTurns(t.Context())
		repair()
		require.Error(t, err)
		require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
		recoveryPass(t, s)
		p, _, err := store.RunProjection(t.Context(), interruptedRun)
		require.NoError(t, err)
		require.Equal(t, "COMPLETED", p.Status)
		require.Equal(t, []string{"done"}, chatTexts(t, s))
	})
	t.Run("notice of an unknown result", func(t *testing.T) {
		s, _, container := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) { r.Status, r.ExecID = "error", "exec" })
		appendTurn(t, s, wholeReply)
		container.state = "stopped"
		require.NoError(t, s.closeUnclosedTurns(t.Context()))
		s.reconcileRecoveredRuntimes(t.Context())
		repair := breakTranscript(t, s)
		err := s.flushRecoveredStops(t.Context())
		repair()
		require.Error(t, err)
		require.NoError(t, s.flushRecoveredStops(t.Context()))
		require.Equal(t, []string{"done"}, chatTexts(t, s))
		require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
	})
}

// A turn whose start is not recorded is not closed as long as somebody works on it.
func TestUnrecordedStartIsNotClosedUnderItsOwner(t *testing.T) {
	s, store, container := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) { r.Status, r.ExecID = "error", "exec" })
	mustExec(t, s.db, `DELETE FROM journal_entries WHERE id='start'`)
	container.state = "stopped"
	require.NoError(t, s.closeUnclosedTurns(t.Context()))
	s.reconcileRecoveredRuntimes(t.Context())
	slot := &slotHandler{busy: true}
	s.SetChatHandler(slot)
	require.NoError(t, s.flushRecoveredStops(t.Context()))
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	require.Zero(t, recoveryTerminalCount(t, s, interruptedRun))
	slot.busy = false
	require.NoError(t, s.flushRecoveredStops(t.Context()))
	require.NoError(t, nextChatTurn(store, t))
}

// stuckLookup never answers which container a crew has.
type stuckLookup struct {
	*crewLookupContainer
	release chan struct{}
}

func (c *stuckLookup) FindCrewContainer(ctx context.Context, _, _ string) (string, bool, error) {
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case <-c.release:
		return "", false, errors.New("released by the test")
	}
}

// A container engine that does not answer must not stop the recovery of
// everything else, nor keep the same turn in front of all others.
func TestStuckContainerEngineDoesNotHoldRecovery(t *testing.T) {
	s, store, container := unclosedChat(t, "confirmed", nil)
	stuck := &stuckLookup{crewLookupContainer: container, release: make(chan struct{})}
	s.container = stuck
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, s.db, `INSERT INTO agents (id, workspace_id, name, slug, status, created_at, updated_at) VALUES ('agent2','ws','Agent 2','agent2','RUNNING',?,?)`, now, now)
	mustExec(t, s.db, `INSERT INTO chats (id, workspace_id, agent_id, message_count, created_at, updated_at) VALUES ('chat2','ws','agent2',1,?,?)`, now, now)
	other := work.HostChatRequest{RunID: "msg_zz_other", WorkspaceID: "ws", AgentID: "agent2", ChatID: "chat2", UserID: "user", TriggerMessageID: "other"}
	_, _, err := store.BeginHostChat(t.Context(), other)
	require.NoError(t, err)
	for _, phase := range []string{"request", "started"} {
		require.NoError(t, store.HostChatPhase(t.Context(), other.RunID, phase))
	}
	raw, err := json.Marshal(orchestrator.RunState{ID: other.RunID, WorkspaceID: "ws", AgentID: "agent2", AgentSlug: "agent2", ContainerID: "runtime", ChatID: "chat2", Status: "completed", ExecID: "exec", StartedAt: time.Now()})
	require.NoError(t, err)
	require.NoError(t, s.state.Set(t.Context(), "agent_runs", other.RunID, raw))
	require.NoError(t, s.inheritOpenChats(t.Context()))
	for range 2 {
		done := make(chan struct{})
		go func() { defer close(done); _ = s.closeUnclosedTurns(t.Context()) }()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			close(stuck.release)
			<-done
			t.Fatal("the pass waits for the container engine")
		}
	}
	p, _, err := store.RunProjection(t.Context(), other.RunID)
	require.NoError(t, err)
	require.True(t, p.Ready, "the other turn never had its turn")
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
}

// When nobody can tell whether a turn holds the chat, the stop is not answered
// with "nothing is running".
func TestStopThatCannotLookIsUnconfirmed(t *testing.T) {
	s, _, _ := unclosedChat(t, "confirmed", nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stopped, reason := s.stopDetachedChat(ctx, "user", "chat")
	require.False(t, stopped)
	require.Equal(t, ws.CancelReasonUnconfirmed, reason)
}

// An agent can be renamed while it works. Its session keeps the earlier name, so
// not finding one under the present name does not prove that it has ended.
func TestRenamedAgentAtWorkKeepsItsChat(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*orchestrator.RunState){
		"no record":                nil,
		"error without a name":     func(r *orchestrator.RunState) { r.Status, r.ExecID, r.AgentSlug = "error", "exec", "" },
		"running without a name":   func(r *orchestrator.RunState) { r.AgentSlug = "" },
		"no container and no name": func(r *orchestrator.RunState) { r.Status, r.ContainerID, r.AgentSlug = "error", "", "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, store, container := unclosedChat(t, "confirmed", edit)
			mustExec(t, s.db, `UPDATE agents SET slug='renamed' WHERE id='agent'`)
			require.NoError(t, s.inheritOpenChats(t.Context()))
			for range 2 {
				recoveryPass(t, s)
				stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
				require.False(t, stopped)
				require.Equal(t, ws.CancelReasonUnconfirmed, reason)
				require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			}
			container.state = "stopped"
			recoveryPass(t, s)
			require.NoError(t, nextChatTurn(store, t))
		})
	}
}

// crewListContainer also lists the containers of a crew by its id.
type crewListContainer struct {
	*crewLookupContainer
	crew []string
}

func (c *crewListContainer) ListCrewContainers(context.Context, string, string) (list []provider.CrewContainerInfo, _ error) {
	list = append(list, provider.CrewContainerInfo{ID: "sidecar", Kind: provider.CrewContainerKindSidecar})
	for _, id := range c.crew {
		list = append(list, provider.CrewContainerInfo{ID: id, Kind: provider.CrewContainerKindCrew})
	}
	return list, nil
}

// A crew can be renamed as well. Its container keeps the earlier name, so not
// finding one under the present name does not prove that it is gone.
func TestRenamedCrewAtWorkKeepsItsChat(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T) (*Server, *work.Store, *crewLookupContainer) {
		s, store, container := unclosedChat(t, "confirmed", nil)
		container.found, container.state = "", "stopped" // what a lookup by the present name finds
		mustExec(t, s.db, `UPDATE crews SET slug='renamed', updated_at='2099-01-01T00:00:00Z' WHERE id='crew'`)
		return s, store, container
	}
	held := func(t *testing.T, s *Server, store *work.Store) {
		_ = s.closeUnclosedTurns(t.Context())
		s.reconcileRecoveredRuntimes(t.Context())
		require.NoError(t, s.flushRecoveredStops(t.Context()))
		stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
		require.False(t, stopped)
		require.Equal(t, ws.CancelReasonUnconfirmed, reason)
		require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	}
	t.Run("found by id", func(t *testing.T) {
		t.Parallel()
		s, store, container := start(t)
		container.state = "running"
		s.container = &crewListContainer{container, []string{"runtime"}}
		held(t, s, store)
		container.state = "stopped"
		recoveryPass(t, s)
		require.NoError(t, nextChatTurn(store, t))
	})
	t.Run("two containers", func(t *testing.T) {
		t.Parallel()
		s, store, container := start(t)
		s.container = &crewListContainer{container, []string{"earlier", "runtime"}}
		held(t, s, store)
	})
	t.Run("none by id", func(t *testing.T) {
		t.Parallel()
		s, store, container := start(t)
		s.container = &crewListContainer{container, nil}
		recoveryPass(t, s)
		require.NoError(t, nextChatTurn(store, t))
	})
	t.Run("no lookup by id", func(t *testing.T) {
		t.Parallel()
		s, store, container := start(t)
		held(t, s, store)
		container.found = "runtime" // the crew started again, and that one ends
		recoveryPass(t, s)
		require.NoError(t, nextChatTurn(store, t))
	})
}

// A chat whose history stays unreadable does not hold its turn, and with it the
// other chats of the agent, for good. A stop waits for one minute, recovery for
// ten, and then the result counts as not known.
func TestChatThatStaysUnreadableIsFreed(t *testing.T) {
	start := func(t *testing.T) (*Server, *work.Store, func()) {
		s, store, _ := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
		appendTurn(t, s, wholeReply)
		return s, store, breakTranscript(t, s)
	}
	pass := func(t *testing.T, s *Server) {
		_ = s.closeUnclosedTurns(t.Context())
		s.reconcileRecoveredRuntimes(t.Context())
		_ = s.flushRecoveredStops(t.Context())
	}
	since := func(t *testing.T, s *Server, d time.Duration) {
		t.Helper()
		_, seen := s.unreadableReplies.Load(interruptedRun)
		require.True(t, seen)
		s.unreadableReplies.Store(interruptedRun, time.Now().Add(-d))
	}
	freed := func(t *testing.T, s *Server, store *work.Store) {
		p, _, err := store.RunProjection(t.Context(), interruptedRun)
		require.NoError(t, err)
		require.True(t, p.Ready)
		require.Equal(t, "FAILED", p.Status)
		require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
		require.NoError(t, nextChatTurn(store, t))
	}
	t.Run("recovery", func(t *testing.T) {
		s, store, repair := start(t)
		defer repair()
		pass(t, s)
		since(t, s, 9*time.Minute)
		pass(t, s)
		require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
		since(t, s, 11*time.Minute)
		pass(t, s)
		freed(t, s, store)
	})
	t.Run("Stop", func(t *testing.T) {
		s, store, repair := start(t)
		defer repair()
		for _, waited := range []time.Duration{0, 50 * time.Second} {
			if waited > 0 {
				since(t, s, waited)
			}
			stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
			require.False(t, stopped)
			require.Equal(t, ws.CancelReasonUnconfirmed, reason)
			require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
		}
		since(t, s, 61*time.Second)
		stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
		require.False(t, stopped)
		require.Equal(t, ws.CancelReasonEnded, reason)
		freed(t, s, store)
	})
	t.Run("readable again", func(t *testing.T) {
		s, store, repair := start(t)
		pass(t, s)
		since(t, s, 9*time.Minute)
		repair()
		recoveryPass(t, s)
		p, _, err := store.RunProjection(t.Context(), interruptedRun)
		require.NoError(t, err)
		require.Equal(t, "COMPLETED", p.Status)
		_, seen := s.unreadableReplies.Load(interruptedRun)
		require.False(t, seen, "the next failure starts to count again")
	})
}

// A start the runtime has not confirmed may still happen. The record keeps
// saying so, for the next server as well, until the container is gone.
func TestUnconfirmedStartStaysHeldWithItsChat(t *testing.T) {
	t.Parallel()
	damaged := func(raw string) func(*testing.T, *Server) {
		return func(t *testing.T, s *Server) {
			require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, []byte(raw)))
		}
	}
	for name, spoil := range map[string]func(*testing.T, *Server){
		"no agent name": func(t *testing.T, s *Server) {
			setRunRecord(t, s, func(r *orchestrator.RunState) { r.AgentSlug, r.StartingExecID = "", "starting" })
		},
		"damaged, start readable":   damaged(`{"id":7,"agent_id":"agent","status":"running","container_id":"runtime","starting_exec_id":"starting"}`),
		"damaged, start unreadable": damaged(`{"id":7,"agent_id":"agent","status":"running","container_id":"runtime","starting_exec_id":7}`),
		"cut off":                   damaged(`{"id":"` + interruptedRun + `","agent_id":"agent","starting_ex`),
	} {
		for _, inherited := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "/restart", false: "/same server"}[inherited], func(t *testing.T) {
				t.Parallel()
				s, store, container := unclosedChat(t, "requested", func(*orchestrator.RunState) {})
				spoil(t, s)
				if inherited {
					require.NoError(t, s.inheritOpenChats(t.Context()))
				}
				heldAfterRestart := func() bool {
					held, err := orchestrator.New(s.container, s.state, s.logger).AgentStartHeld(t.Context(), "agent")
					require.NoError(t, err)
					return held
				}
				for range 2 {
					recoveryPass(t, s)
					stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
					require.False(t, stopped)
					require.Equal(t, ws.CancelReasonUnconfirmed, reason)
					require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
					require.True(t, heldAfterRestart())
				}
				container.state = "stopped"
				recoveryPass(t, s)
				require.False(t, heldAfterRestart())
				require.NoError(t, nextChatTurn(store, t))
			})
		}
	}
}
