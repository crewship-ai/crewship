package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// A stop that failed leaves the turn waiting with its agent running. Once the
// process has ended, nothing but that end is needed to free both, neither a
// record of the exec nor a person: in the server that held it, and in the next.
func TestHeldChatTurnIsFreedByTheEndOfItsProcess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, origin, says string
		restart            bool
	}{
		{"it ended by itself", orchestrator.DetachedConfirmedGoneOrigin, "its result is not known", false},
		{"the loop guard ended it", orchestrator.LoopDetectedOrigin, "its result is not known", false},
		{"a later stop of the chat ended it", orchestrator.ChatStopOrigin, "", false},
		{"a later stop of the agent ended it", "agent_stop", "", false},
		{"the server had restarted", "", interruptedChatMessage, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", false)
			if err := store.FinishHostChat(t.Context(), interruptedRun, work.HostChatResult{Status: "FAILED"}); err != nil {
				t.Fatal(err)
			}
			var state, reason string
			if err := s.db.QueryRow(`SELECT w.state, a.end_reason FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, interruptedRun).Scan(&state, &reason); err != nil ||
				state != "needs_reconciliation" || reason != "protected host capture awaiting retained result" {
				t.Fatalf("fixture: %s, %q, %v", state, reason, err)
			}
			if err := nextChatTurn(store, t); err == nil {
				t.Fatal("fixture: the chat is free already")
			}
			if tc.restart {
				s.recoverOrphanedRuns(t.Context())
			} else {
				status := "error"
				failed := tc.origin == orchestrator.DetachedConfirmedGoneOrigin || tc.origin == orchestrator.LoopDetectedOrigin
				if !failed {
					status = "cancelled"
				}
				raw, err := json.Marshal(orchestrator.RunState{ID: interruptedRun, WorkspaceID: "ws", AgentID: "agent", AgentSlug: "agent", ContainerID: "runtime",
					ChatID: "chat", Status: status, StopJournalPending: true, StopOrigin: tc.origin})
				if err != nil {
					t.Fatal(err)
				}
				if err := s.state.Set(t.Context(), "agent_runs", interruptedRun, raw); err != nil {
					t.Fatal(err)
				}
				if err := s.flushRecoveredStops(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			// The outbox compares the two. Where they differ it can never finish.
			var outcome, entry string
			if err := s.journalWriter.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT a.run_status, j.entry_type FROM work_attempts a JOIN journal_entries j ON j.trace_id=a.run_id
 WHERE a.run_id=? AND j.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')`, interruptedRun).Scan(&outcome, &entry); err != nil {
				t.Fatal(err)
			}
			want := "CANCELLED"
			if tc.says == "its result is not known" {
				want = "FAILED"
			}
			if outcome != want || entry != "run."+strings.ToLower(want) {
				t.Fatalf("the work says %s and the history %s, want %s in both", outcome, entry, want)
			}
			// A chat's stop ends the run, never the agent. The agent's own stop
			// shows on its page, and it takes the next message all the same.
			wantAgent := "IDLE"
			if tc.origin == "agent_stop" {
				wantAgent = "STOPPED"
			}
			var agent string
			if err := s.db.QueryRow(`SELECT status FROM agents WHERE id='agent'`).Scan(&agent); err != nil || agent != wantAgent {
				t.Fatalf("agent %s, %v", agent, err)
			}
			msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
			if err != nil || len(msgs) != 1 || !strings.Contains(msgs[0].Content, tc.says) {
				t.Fatalf("the chat says %+v, %v; want %q", msgs, err, tc.says)
			}
			if tc.says == "" && !isStoppedMark(msgs[0]) {
				t.Fatalf("the chat shows %+v, want the bare mark of a stop", msgs[0])
			}
			if err := nextChatTurn(store, t); err != nil {
				t.Fatalf("the next message is refused: %v", err)
			}
		})
	}
}
