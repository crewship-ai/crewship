package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// captureContainer is a crew container that can be started again. Docker keeps
// the exec of an earlier start with exit 137, Podman answers 404 for it.
type captureContainer struct {
	*recoveredProbeContainer
	restarted  bool
	inspectErr error
	podman     bool
	exec       endedExec
	restoreErr error
}

func (c *captureContainer) HostCaptureStartEnded(_ context.Context, authority json.RawMessage, id string) (bool, error) {
	if string(authority) != `{"start":"first"}` || id != "runtime" {
		return false, errors.New("foreign authority")
	}
	return c.restarted && c.inspectErr == nil, c.inspectErr
}

func (c *captureContainer) PrepareHostCapture(context.Context, provider.ExecConfig, string, []string) (string, json.RawMessage, error) {
	return "", nil, errors.New("recovery must not start anything")
}

func (c *captureContainer) RestoreHostCapture(runoutput.HostInput, string) (runoutput.HostExecutor, io.Closer, error) {
	if c.podman && c.restarted {
		return nil, nil, errors.New("no such exec session")
	}
	if c.restoreErr != nil {
		return nil, nil, c.restoreErr
	}
	return c.exec, io.NopCloser(strings.NewReader("")), nil
}

type endedExec struct {
	running bool
	err     error
}

func (endedExec) Start(context.Context, runoutput.HostCommand) (*runoutput.HostExecution, error) {
	return nil, errors.New("recovery must not start anything")
}
func (e endedExec) Inspect(context.Context, string) (bool, int, error) { return e.running, 137, e.err }
func (endedExec) Stop(context.Context, string) error                   { return nil }

// newLostChat is a parked chat turn in a container that still runs, with a
// process in it that the agent had started.
func newLostChat(t *testing.T, code int, reason string) (retainedChat, *captureContainer) {
	t.Helper()
	return newLostChatSaying(t, codexLateAnswer, code, reason)
}

func newLostChatSaying(t *testing.T, output string, code int, reason string) (retainedChat, *captureContainer) {
	t.Helper()
	c := newRetainedChat(t, "CODEX_CLI", output, code, reason)
	box := &captureContainer{recoveredProbeContainer: &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", left: "LEFT"}}
	c.s.container = box
	c.s.orchestrator = orchestratorFor(t, c)
	c.run.Output.Authority = json.RawMessage(`{"start":"first"}`)
	c.saveRun(t)
	mustExec(t, c.s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,trace_id) VALUES('started','retained-ws','retained-agent','2026-12-31T00:00:00.000Z','run.started','info','system','started','{"chat_id":"chat"}',?)`, c.run.ID)
	return c, box
}

// passes is what the server does every 30 seconds, late enough for a helper that
// was still writing its result.
func (c retainedChat) passes(t *testing.T) {
	t.Helper()
	for range 2 {
		for id := range c.s.lostCaptures {
			c.s.lostCaptures[id] = time.Now().Add(-time.Minute)
		}
		_ = c.s.flushRetainedOutput(t.Context())
		require.NoError(t, c.s.flushRecoveredStops(t.Context()))
	}
}

func (c retainedChat) stop(t *testing.T) (bool, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	return c.s.stopDetachedChat(ctx, "user", "chat")
}

func (c retainedChat) requireHeld(t *testing.T) {
	t.Helper()
	c.passes(t)
	require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
	require.Empty(t, c.replies(t))
	require.Zero(t, recoveryTerminalCount(t, c.s, c.run.ID))
}

// requireFreed checks the end of the turn: one reply, one end, one attempt.
func (c retainedChat) requireFreed(t *testing.T, explanation string) {
	t.Helper()
	for range 2 {
		c.passes(t)
		replies := c.replies(t)
		require.Len(t, replies, 1)
		require.Equal(t, explanation, failureText(replies[0]))
		require.Equal(t, 1, recoveryTerminalCount(t, c.s, c.run.ID))
	}
	_, _, err := c.store.BeginHostChat(t.Context(), c.req)
	require.ErrorIs(t, err, work.ErrStaleGeneration, "the same message never runs again")
	var attempts int
	require.NoError(t, c.s.db.QueryRow(`SELECT count(*) FROM work_attempts`).Scan(&attempts))
	require.Equal(t, 1, attempts)
	require.NoError(t, c.nextTurn(t))
}

// The start the run belonged to has ended, and every process with it.
func TestRestartedContainerFreesTheChat(t *testing.T) {
	for _, tc := range []struct {
		name, reason, explanation string
		code                      int
	}{
		{"no final event", "exited", unfinishedReplyChatMessage, 0},
		{"forced end", "execution_cancelled", unfinishedReplyChatMessage, 137},
		{"output limit", "output_limit", "The agent was stopped: it wrote more output than one run may keep (64 MB). What it wrote before that is kept, and so are its files. Ask it to write long results to a file, or split the task.", 137},
		{"lost result", "", unknownResultChatMessage, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, box := newLostChat(t, tc.code, tc.reason)
			c.requireHeld(t)
			box.restarted, box.inspectErr = true, errors.New("runtime unavailable")
			c.requireHeld(t)
			box.inspectErr = nil
			c.requireFreed(t, tc.explanation)
		})
	}
}

func TestLostCaptureWaitsForItsHelper(t *testing.T) {
	c, box := newLostChat(t, 0, "")
	box.state = "stopped"
	_ = c.s.flushRetainedOutput(t.Context())
	require.NoError(t, c.s.flushRecoveredStops(t.Context()))
	require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork, "the helper may still write the result")
	c.requireFreed(t, unknownResultChatMessage)
}

// Exit 137 after a restart is the end of the container, not an agent's result.
func TestKilledWithItsContainerHasNoResult(t *testing.T) {
	c, box := newLostChat(t, 137, "exited")
	box.restarted = true
	c.requireFreed(t, unknownResultChatMessage)
	_, p := c.outcome(t)
	require.Equal(t, unknownResultChatMessage, *p.Result.ErrorMessage)
	require.NotContains(t, c.stored(t), "exit 137")
}

func TestStopOfLostCapture(t *testing.T) {
	for _, reason := range []string{"", "execution_cancelled"} {
		for _, podman := range []bool{false, true} {
			for _, status := range []string{"running", "error", "completed", "cancelled"} {
				t.Run(strings.Join([]string{"capture", reason, status, map[bool]string{false: "docker", true: "podman"}[podman]}, "_"), func(t *testing.T) {
					c, box := newLostChat(t, 137, reason)
					box.podman = podman
					c.run.Status = status
					c.saveRun(t)
					stopped, why := c.stop(t)
					require.False(t, stopped)
					require.Equal(t, ws.CancelReasonUnconfirmed, why)
					c.requireHeld(t)
					if reason == "" { // the agent ended and left no result
						require.Contains(t, c.s.lostCaptures, c.run.ID)
					} else { // only its leader was killed
						box.restarted = true
					}
					_, why = c.stop(t)
					require.NotEqual(t, ws.CancelReasonUnconfirmed, why)
					require.Len(t, c.replies(t), 1)
					require.NoError(t, c.nextTurn(t))
				})
			}
		}
	}
}

func TestUnreadableCaptureIsNeverShown(t *testing.T) {
	for _, damage := range []string{"missing identity", "foreign identity"} {
		for _, end := range []string{"container stopped", "container restarted", "stop"} {
			t.Run(damage+", "+end, func(t *testing.T) {
				c, box := newLostChat(t, 0, "exited")
				identity := filepath.Join(filepath.Dir(c.run.Output.Directory), "identity.json")
				require.NoError(t, os.Remove(identity))
				if damage == "foreign identity" {
					raw, err := json.Marshal(runoutput.HostIdentity{Version: 1, ContainerID: "other", ExecID: "other", Deadline: c.run.Output.Deadline})
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(identity, raw, 0600))
				}
				c.requireHeld(t)
				_, why := c.stop(t)
				require.Equal(t, ws.CancelReasonUnconfirmed, why)
				c.requireHeld(t)
				if end == "container stopped" {
					box.state = "stopped"
				} else {
					box.restarted = true
				}
				if end == "stop" {
					_, why = c.stop(t)
					require.NotEqual(t, ws.CancelReasonUnconfirmed, why)
					require.NoError(t, c.nextTurn(t))
				} else {
					c.passes(t)
					require.NoError(t, c.nextTurn(t))
				}
				require.Len(t, c.replies(t), 1)
				require.NotContains(t, c.stored(t), "late answer")
			})
		}
	}
}

// Nobody can say whose output it is. The turn ends, the output stays hidden and
// no row of the other owner changes.
func TestUnverifiedCaptureEndsOnlyItsOwnTurn(t *testing.T) {
	foreign := `SELECT COALESCE(group_concat(id||entry_type||payload),'') FROM journal_entries WHERE workspace_id='foreign'`
	for _, end := range []string{"container stopped", "container restarted", "stop"} {
		t.Run(end, func(t *testing.T) {
			c, box := newLostChat(t, 0, "exited")
			mustExec(t, c.s.db, `INSERT INTO workspaces(id,name,slug) VALUES('foreign','Foreign','foreign')`)
			mustExec(t, c.s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('foreign-agent','foreign','Secret owner','foreign','RUNNING')`)
			mustExec(t, c.s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,trace_id) VALUES('foreign-start','foreign','foreign-agent','2026-12-31T00:00:00.000Z','run.started','info','system','started','{}',?)`, c.run.ID)
			var before, after string
			require.NoError(t, c.s.db.QueryRow(foreign).Scan(&before))
			c.passes(t)
			require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
			require.Empty(t, c.replies(t))
			switch end {
			case "container stopped":
				box.state = "stopped"
			case "container restarted":
				box.restarted = true
			case "stop": // the agent itself has ended, its container runs on
				_, why := c.stop(t)
				require.NotEqual(t, ws.CancelReasonUnconfirmed, why)
			}
			c.passes(t)
			c.passes(t)
			state, p := c.outcome(t)
			require.Equal(t, work.StateFailed, state)
			require.Equal(t, "FAILED", p.Status)
			replies := c.replies(t)
			require.Len(t, replies, 1)
			require.Equal(t, *p.Result.ErrorMessage, replies[0].Content)
			if end == "stop" {
				require.Contains(t, replies[0].Content, "may still finish", "its container runs on")
			} else {
				require.Equal(t, work.ReasonUnverifiedCapture, replies[0].Content)
			}
			for _, secret := range []string{"late answer", "foreign", "Secret owner"} {
				require.NotContains(t, strings.ReplaceAll(c.stored(t), before, ""), secret)
			}
			require.NoError(t, c.s.db.QueryRow(foreign).Scan(&after))
			require.Equal(t, before, after)
			require.NoError(t, c.nextTurn(t))
		})
	}
}

// A record that names another agent than the work cannot end that work.
func TestUnverifiedCaptureLeavesForeignWorkAlone(t *testing.T) {
	c, box := newLostChat(t, 0, "exited")
	mustExec(t, c.s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('other-agent','retained-ws','Other','other','RUNNING')`)
	c.run.AgentID = "other-agent"
	c.saveRun(t)
	box.state = "stopped"
	c.requireHeld(t)
	_, why := c.stop(t)
	require.Equal(t, ws.CancelReasonUnconfirmed, why)
	c.requireHeld(t)
}

func TestStopOfWorkingCaptureDoesNotWaitForASweep(t *testing.T) {
	c, box := newLostChat(t, 0, "")
	box.exec.running = true
	c.s.retainedOutputMu.Lock()
	defer c.s.retainedOutputMu.Unlock()
	start := time.Now()
	settled, _ := c.s.stopLostCapture(t.Context(), c.run.ID, false)
	require.False(t, settled)
	require.Less(t, time.Since(start), 2*time.Second)
}

// The record of the run may have ended long before its turn.
func TestRecoveryIgnoresTheStatusOfTheRecord(t *testing.T) {
	for _, status := range []string{"error", "completed", "cancelled"} {
		for reason, explanation := range map[string]string{"": unknownResultChatMessage, "exited": unfinishedReplyChatMessage} {
			t.Run(status+"_"+reason, func(t *testing.T) {
				c, box := newLostChat(t, 0, reason)
				c.run.Status = status
				c.saveRun(t)
				c.requireHeld(t)
				box.restarted = true
				c.requireFreed(t, explanation)
			})
		}
	}
}

// The history can have lost the start of an old run. Its end still counts.
func TestLostCaptureWithoutARecordedStart(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "recovery", true: "stop"}[stop], func(t *testing.T) {
			c, box := newLostChat(t, 0, "")
			mustExec(t, c.s.db, `DELETE FROM journal_entries WHERE entry_type='run.started'`)
			c.requireHeld(t)
			box.restarted = true
			if stop {
				_, why := c.stop(t)
				require.Equal(t, ws.CancelReasonEnded, why)
			}
			c.requireFreed(t, unknownResultChatMessage)
		})
	}
}

// A finished reply that cannot be read right now is not lost.
func TestUnreadableReplyIsShownLater(t *testing.T) {
	for _, file := range []string{"identity.json", "output/checkpoint.json", "output/events.jsonl"} {
		for _, stop := range []bool{false, true} {
			t.Run(file+map[bool]string{false: " recovery", true: " stop"}[stop], func(t *testing.T) {
				c, box := newLostChat(t, 0, "exited")
				repair := c.makeUnreadable(t, file)
				box.restarted = true
				if stop {
					_, why := c.stop(t)
					require.Equal(t, ws.CancelReasonUnconfirmed, why)
				}
				c.requireHeld(t)
				repair()
				c.passes(t)
				replies := c.replies(t)
				require.Len(t, replies, 1)
				require.Equal(t, "late answer", replies[0].Content)
				require.NoError(t, c.nextTurn(t))
			})
		}
	}
}

// Nobody waits for good for a file that stays unreadable.
func TestReplyThatStaysUnreadableFreesTheChat(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
		wait time.Duration
	}{{"recovery", false, 10 * time.Minute}, {"stop", true, time.Minute}} {
		t.Run(tc.name, func(t *testing.T) {
			c, box := newLostChat(t, 0, "exited")
			c.makeUnreadable(t, "output/events.jsonl")
			box.restarted = true
			try := func(ago time.Duration) {
				if _, seen := c.s.lostCaptures[c.run.ID]; seen {
					c.s.lostCaptures[c.run.ID] = time.Now().Add(-ago)
				}
				if tc.stop {
					_, _ = c.stop(t)
				} else {
					_ = c.s.flushRetainedOutput(t.Context())
				}
			}
			try(0)
			try(tc.wait - 10*time.Second)
			require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
			try(tc.wait)
			c.requireFreed(t, unknownResultChatMessage)
		})
	}
}

// The record of a run whose owner cannot be verified must not keep its crew busy.
func TestUnverifiedCaptureWithoutAResultFreesTheCrew(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "recovery", true: "stop"}[stop], func(t *testing.T) {
			c, box := newLostChat(t, 0, "")
			c.run.CrewID = "crew"
			c.saveRun(t)
			mustExec(t, c.s.db, `INSERT INTO workspaces(id,name,slug) VALUES('foreign','Foreign','foreign')`)
			mustExec(t, c.s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,trace_id) VALUES('foreign-start','foreign','foreign-agent','2026-12-31T00:00:00.000Z','run.started','info','system','started','{}',?)`, c.run.ID)
			c.requireHeld(t)
			require.ErrorIs(t, c.s.orchestrator.VerifyCrewPruneIdle(t.Context(), []string{"crew"}), provider.ErrRuntimeOccupied)
			var before, after int
			require.NoError(t, c.s.db.QueryRow(`SELECT count(*) FROM journal_entries`).Scan(&before))
			box.restarted = true
			if stop {
				_, why := c.stop(t)
				require.Equal(t, ws.CancelReasonEnded, why)
			}
			c.passes(t)
			require.NoError(t, c.nextTurn(t))
			require.NoError(t, c.s.orchestrator.VerifyCrewPruneIdle(t.Context(), []string{"crew"}))
			require.NotErrorIs(t, c.s.orchestrator.VerifyRuntimeIdle(t.Context(), "crew", "runtime"), provider.ErrRuntimeOccupied)
			require.NoError(t, c.s.db.QueryRow(`SELECT count(*) FROM journal_entries`).Scan(&after))
			require.Equal(t, before, after)
		})
	}
}

// A file that stays unreadable must not hold the chat for as long as the crew's
// container runs, once the agent itself has provably ended.
func TestStopOfUnreadableReplyInARunningContainer(t *testing.T) {
	for _, file := range []string{"identity.json", "output/checkpoint.json", "output/events.jsonl"} {
		for _, repaired := range []bool{false, true} {
			t.Run(file+map[bool]string{false: " stays", true: " repaired"}[repaired], func(t *testing.T) {
				c, _ := newLostChatSaying(t, codexLateAnswer+codexTurnEnd, 0, "exited")
				c.run.ExecID = "actual-exec"
				c.saveRun(t)
				repair := c.makeUnreadable(t, file)
				_, why := c.stop(t)
				require.Equal(t, ws.CancelReasonUnconfirmed, why)
				since, seen := c.s.lostCaptures[c.run.ID]
				require.True(t, seen, "the first stop starts the wait")
				c.s.lostCaptures[c.run.ID] = since.Add(-50 * time.Second)
				_, why = c.stop(t)
				require.Equal(t, ws.CancelReasonUnconfirmed, why)
				require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
				require.Empty(t, c.replies(t))
				if repaired {
					repair()
					c.passes(t)
					require.Len(t, c.replies(t), 1)
					require.Equal(t, "late answer", c.replies(t)[0].Content)
					require.NoError(t, c.nextTurn(t))
					return
				}
				c.s.lostCaptures[c.run.ID] = since.Add(-time.Minute)
				_, why = c.stop(t)
				require.Equal(t, ws.CancelReasonEnded, why)
				c.requireFreed(t, unknownResultCommandChatMessage)
			})
		}
	}
}

// The same holds for a result that is missing or damaged. It may only be late.
func TestStopOfLostReplyInARunningContainer(t *testing.T) {
	for _, tc := range []struct{ name, file, content string }{
		{name: "no result yet"},
		{name: "missing capture", file: "output"},
		{name: "missing checkpoint", file: "output/checkpoint.json"},
		{name: "damaged checkpoint", file: "output/checkpoint.json", content: "{"},
		{name: "damaged events", file: "output/events.jsonl", content: "{"},
		{name: "missing identity", file: "identity.json"},
		{name: "damaged identity", file: "identity.json", content: "{"},
	} {
		for _, late := range []bool{false, true} {
			if late && tc.file == "" {
				continue
			}
			t.Run(tc.name+map[bool]string{false: " stays", true: " arrives late"}[late], func(t *testing.T) {
				reason := "exited"
				if tc.file == "" {
					reason = ""
				}
				c, _ := newLostChatSaying(t, codexLateAnswer+codexTurnEnd, 0, reason)
				c.run.ExecID = "actual-exec"
				c.saveRun(t)
				path := filepath.Join(filepath.Dir(c.run.Output.Directory), tc.file)
				if tc.file != "" {
					require.NoError(t, os.Rename(path, path+".away"))
				}
				if tc.content != "" {
					require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
				}
				c.requireHeld(t) // nothing frees it by itself
				require.NotContains(t, c.s.lostCaptures, c.run.ID)
				_, why := c.stop(t)
				require.Equal(t, ws.CancelReasonUnconfirmed, why)
				since, seen := c.s.lostCaptures[c.run.ID]
				require.True(t, seen, "the first stop starts the wait")
				c.s.lostCaptures[c.run.ID] = since.Add(-20 * time.Second)
				_, why = c.stop(t)
				require.Equal(t, ws.CancelReasonUnconfirmed, why)
				require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
				require.Empty(t, c.replies(t))
				if late {
					require.NoError(t, os.Rename(path+".away", path))
					c.passes(t)
					require.Len(t, c.replies(t), 1)
					require.Equal(t, "late answer", c.replies(t)[0].Content)
					require.NoError(t, c.nextTurn(t))
					return
				}
				c.s.lostCaptures[c.run.ID] = since.Add(-30 * time.Second)
				_, why = c.stop(t)
				require.Equal(t, ws.CancelReasonEnded, why)
				c.requireFreed(t, unknownResultCommandChatMessage)
			})
		}
	}
}

// Without proof that the agent ended, no wait is long enough.
func TestUnreadableReplyOfAnUnprovenEndStaysHeld(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*testing.T, retainedChat, *captureContainer)
	}{
		{"agent runs", func(_ *testing.T, _ retainedChat, b *captureContainer) { b.exec.running = true }},
		{"runtime gives no answer", func(_ *testing.T, _ retainedChat, b *captureContainer) { b.exec.err = errors.New("unavailable") }},
		{"only the leader was killed", func(t *testing.T, c retainedChat, b *captureContainer) {
			b.left = "LEFT"
			require.NoError(t, runoutput.RequestHostStop(filepath.Dir(c.run.Output.Directory)))
		}},
		{"execution unknown", func(t *testing.T, c retainedChat, _ *captureContainer) {
			c.run.ExecID = ""
			c.saveRun(t)
			require.NoError(t, os.Remove(filepath.Join(filepath.Dir(c.run.Output.Directory), "identity.json")))
		}},
		{"foreign execution", func(t *testing.T, c retainedChat, _ *captureContainer) {
			raw, err := json.Marshal(runoutput.HostIdentity{Version: 1, ContainerID: "other", ExecID: "other", Deadline: c.run.Output.Deadline})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(c.run.Output.Directory), "identity.json"), raw, 0600))
		}},
	} {
		for _, lost := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: ", unreadable", true: ", lost"}[lost], func(t *testing.T) {
				c, box := newLostChat(t, 0, "exited")
				c.run.ExecID = "actual-exec"
				c.saveRun(t)
				if lost {
					require.NoError(t, os.Remove(filepath.Join(c.run.Output.Directory, "checkpoint.json")))
				} else {
					c.makeUnreadable(t, "output/events.jsonl")
				}
				tc.set(t, c, box)
				c.s.lostCaptures = map[string]time.Time{}
				for range 2 {
					_, why := c.stop(t)
					require.Equal(t, ws.CancelReasonUnconfirmed, why)
					c.s.lostCaptures[c.run.ID] = time.Now().Add(-time.Hour)
				}
				require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
				require.Empty(t, c.replies(t))
			})
		}
	}
}

// A stop that killed the whole process tree of the agent proves its end too.
func TestStoppedAgentWithAnUnreadableReplyFreesTheChat(t *testing.T) {
	c, _ := newLostChat(t, 0, "exited")
	c.run.ExecID = "actual-exec"
	c.saveRun(t)
	dir := filepath.Dir(c.run.Output.Directory)
	require.NoError(t, runoutput.RequestHostStop(dir))
	require.NoError(t, runoutput.RecordHostStopConfirmed(dir, "actual-exec"))
	c.makeUnreadable(t, "output/events.jsonl")
	_, _ = c.stop(t)
	require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
	c.s.lostCaptures[c.run.ID] = time.Now().Add(-time.Minute)
	_, _ = c.stop(t)
	require.NoError(t, c.nextTurn(t))
	require.Len(t, c.replies(t), 1)
}

// makeUnreadable puts a link to itself in the place of file: opening it fails for
// every user, root included. The returned function brings the file back.
func (c retainedChat) makeUnreadable(t *testing.T, file string) (repair func()) {
	t.Helper()
	path := filepath.Join(filepath.Dir(c.run.Output.Directory), file)
	require.NoError(t, os.Rename(path, path+".away"))
	require.NoError(t, os.Symlink(path, path))
	_, err := c.s.orchestrator.ReadRetainedRunResult(t.Context(), c.run)
	require.True(t, orchestrator.CaptureUnreadable(err), "%v", err)
	return func() {
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Rename(path+".away", path))
	}
}

// The runtime forgets an execution some minutes after its end, while the crew's
// container runs on. A person may ask to stop the chat only then.
func TestLateStopOfAForgottenExecution(t *testing.T) {
	spoil := map[string]func(*testing.T, retainedChat){
		"missing": func(t *testing.T, c retainedChat) {
			require.NoError(t, os.Remove(filepath.Join(c.run.Output.Directory, "checkpoint.json")))
		},
		"damaged": func(t *testing.T, c retainedChat) {
			require.NoError(t, os.WriteFile(filepath.Join(c.run.Output.Directory, "checkpoint.json"), []byte("{"), 0600))
		},
		"unreadable": func(t *testing.T, c retainedChat) { c.makeUnreadable(t, "output/events.jsonl") },
	}
	forgotten := fmt.Errorf("inspect: %w", provider.ErrExecNotFound)
	for _, tc := range []struct {
		name  string
		free  bool
		set   func(*testing.T, retainedChat, *captureContainer)
		first error // what the runtime answers to the first stop
	}{
		{"both stops late", true, nil, forgotten},
		{"second stop late", true, nil, nil},
		{"stopped with its process tree", true, func(t *testing.T, c retainedChat, b *captureContainer) {
			dir := filepath.Dir(c.run.Output.Directory)
			require.NoError(t, runoutput.RequestHostStop(dir))
			require.NoError(t, runoutput.RecordHostStopConfirmed(dir, "actual-exec"))
			b.left = "UNKNOWN"
		}, forgotten},
		{"only the leader was killed", false, func(t *testing.T, c retainedChat, b *captureContainer) {
			b.left = "LEFT"
			require.NoError(t, runoutput.RequestHostStop(filepath.Dir(c.run.Output.Directory)))
		}, forgotten},
		{"its stop was refused, then it ended", true, func(t *testing.T, c retainedChat, _ *captureContainer) {
			require.NoError(t, runoutput.RequestHostStop(filepath.Dir(c.run.Output.Directory)))
		}, forgotten},
		{"its stop was refused, then it ended, known", true, func(t *testing.T, c retainedChat, b *captureContainer) {
			require.NoError(t, runoutput.RequestHostStop(filepath.Dir(c.run.Output.Directory)))
			b.restoreErr = nil
		}, nil},
		{"agent lives", false, func(_ *testing.T, _ retainedChat, b *captureContainer) { b.left = "LEFT" }, forgotten},
		{"nobody can tell", false, func(_ *testing.T, _ retainedChat, b *captureContainer) { b.left = "UNKNOWN" }, forgotten},
		{"container cannot be inspected", false, func(_ *testing.T, _ retainedChat, b *captureContainer) { b.inspectErr = errors.New("unavailable") }, forgotten},
		{"container is paused", false, func(_ *testing.T, _ retainedChat, b *captureContainer) { b.state = "paused" }, forgotten},
		{"other error", false, func(_ *testing.T, _ retainedChat, b *captureContainer) { b.restoreErr = errors.New("unavailable") }, errors.New("unavailable")},
	} {
		for kind, damage := range spoil {
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				c, box := newLostChatSaying(t, codexLateAnswer+codexTurnEnd, 0, "exited")
				c.run.ExecID = "actual-exec"
				c.saveRun(t)
				c.s.lostCaptures = map[string]time.Time{}
				damage(t, c)
				box.restoreErr, box.left = forgotten, ""
				if tc.set != nil {
					tc.set(t, c, box)
				}
				later := box.restoreErr
				box.restoreErr = tc.first
				_, why := c.stop(t)
				require.Equal(t, ws.CancelReasonUnconfirmed, why)
				require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
				_, seen := c.s.lostCaptures[c.run.ID]
				require.Equal(t, tc.free, seen)
				c.s.lostCaptures[c.run.ID] = time.Now().Add(-time.Hour)
				box.restoreErr = later
				_, why = c.stop(t)
				if tc.free {
					require.Equal(t, ws.CancelReasonEnded, why)
					c.requireFreed(t, unknownResultCommandChatMessage)
					return
				}
				require.Equal(t, ws.CancelReasonUnconfirmed, why)
				require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
				require.Empty(t, c.replies(t))
			})
		}
	}
}

// A restart of the service asks the helper to stop the agent. When the host
// refuses that, the helper keeps no output from then on, and the agent works to
// its end. Nobody has to press Stop for the chat to go on after that.
func TestChatGoesOnAfterARefusedStop(t *testing.T) {
	forgotten := fmt.Errorf("inspect: %w", provider.ErrExecNotFound)
	for _, helper := range []string{"killed", "lived on"} {
		for name, restoreErr := range map[string]error{"known": nil, "forgotten": forgotten} {
			for _, by := range []string{"itself", "stop"} {
				t.Run(helper+", "+name+", by "+by, func(t *testing.T) {
					c, box := newLostChatSaying(t, codexLateAnswer, 0, "execution_cancelled")
					want := unknownResultChatMessage
					if helper == "killed" {
						c, box = newLostChatSaying(t, codexLateAnswer, 0, "")
					}
					c.run.ExecID = "actual-exec"
					c.saveRun(t)
					var logged bytes.Buffer
					c.s.logger = slog.New(slog.NewTextHandler(&logged, nil))
					require.NoError(t, runoutput.RequestHostStop(filepath.Dir(c.run.Output.Directory)))
					box.exec, box.restoreErr = endedExec{running: true}, nil
					c.requireHeld(t)
					box.exec, box.restoreErr = endedExec{}, restoreErr
					for _, left := range []string{"LEFT", "UNKNOWN"} {
						box.left = left
						c.requireHeld(t)
					}
					box.left = ""
					if by == "stop" {
						if helper == "killed" { // its result may come late; and a stop leaves open what still runs
							_, why := c.stop(t)
							require.Equal(t, ws.CancelReasonUnconfirmed, why)
							c.s.lostCaptures[c.run.ID] = time.Now().Add(-time.Minute)
							want = unknownResultCommandChatMessage
						}
						_, why := c.stop(t)
						require.Equal(t, ws.CancelReasonEnded, why)
					}
					c.requireFreed(t, want)
					if helper == "killed" { // a lasting reason is told once, not on every pass
						require.Equal(t, 1, strings.Count(logged.String(), c.run.ID+": its agent still runs"), logged.String())
					}
				})
			}
		}
	}
}
