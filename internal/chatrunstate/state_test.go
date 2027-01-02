package chatrunstate

import (
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
)

func TestDerive(t *testing.T) {
	user := conversation.Message{ID: "u", Role: conversation.RoleUser, Content: "q"}
	reply := conversation.Message{ID: "a", RunID: "r", Role: conversation.RoleAssistant, Content: "partial"}
	cancelled := func(string) Outcome { return Outcome{Kind: "run.cancelled", Known: true} }
	cases := []struct {
		name string
		in   Inputs
		want State
	}{
		{"empty chat", Inputs{}, State{Status: Idle}},
		{"active wins", Inputs{Active: true, ActiveRunID: "r2", Tail: []conversation.Message{user, reply}, Revision: 2}, State{Status: Running, RunID: "r2", Revision: 2, LastMessageID: "a"}},
		{"reply without journal", Inputs{Tail: []conversation.Message{user, reply}, Revision: 2}, State{Status: Completed, RunID: "r", Revision: 2, LastMessageID: "a"}},
		{"stopped reply", Inputs{Tail: []conversation.Message{user, reply}, Revision: 2, RunOutcome: cancelled}, State{Status: Stopped, RunID: "r", Revision: 2, LastMessageID: "a", PartialSaved: true, InterruptCause: CauseStoppedByPerson}},
		{"empty stopped reply saves nothing", Inputs{Tail: []conversation.Message{user, {ID: "a", RunID: "r", Role: conversation.RoleAssistant}}, Revision: 2, RunOutcome: cancelled}, State{Status: Stopped, RunID: "r", Revision: 2, LastMessageID: "a", InterruptCause: CauseStoppedByPerson}},
		{"unanswered user without a run", Inputs{Tail: []conversation.Message{user}, Revision: 1}, State{Status: Idle, Revision: 1, LastMessageID: "u"}},
		{"unanswered native instruction", Inputs{Tail: []conversation.Message{{ID: "n", Role: conversation.RoleUser, NativeCraftInstruction: true}}, Revision: 1, LatestRun: func() (string, Outcome) { t.Fatal("no run lookup for an instruction"); return "", Outcome{} }}, State{Status: Idle, Revision: 1, LastMessageID: "n"}},
		{"recovery turn after a saved partial", Inputs{Tail: []conversation.Message{user, reply, {ID: RecoveryMessagePrefix + "r", Role: conversation.RoleSystem}}, Revision: 3}, State{Status: Interrupted, RunID: "r", Revision: 3, LastMessageID: RecoveryMessagePrefix + "r", PartialSaved: true, InterruptCause: CauseServerRestart}},
		{"recovery turn of a run a person had stopped", Inputs{Tail: []conversation.Message{user, {ID: RecoveryMessagePrefix + "r", Role: conversation.RoleSystem}}, Revision: 2, RunOutcome: func(string) Outcome {
			return Outcome{Kind: "run.cancelled", Reason: "chat_stop_after_restart", StopOrigin: "chat_stop", CommandMayFinish: true, Known: true}
		}}, State{Status: Stopped, RunID: "r", Revision: 2, LastMessageID: RecoveryMessagePrefix + "r", InterruptCause: CauseStoppedByPerson, StopState: StopCommandMayFinish}},
		{"system error turn closes the run", Inputs{Tail: []conversation.Message{user, {ID: "e", RunID: "r", Role: conversation.RoleSystem}}, Revision: 2}, State{Status: Completed, RunID: "r", Revision: 2, LastMessageID: "e"}},
		// A turn the ledger still holds for reconciliation is never reported
		// finished, whatever the transcript ends with.
		{"held turn is not finished", Inputs{Tail: []conversation.Message{user, {ID: "e", RunID: "r", Role: conversation.RoleSystem}}, Revision: 2, HeldTurn: func() Held { return Held{WorkID: "w", RunID: "r9", Reason: HeldNeedsReconciliation} }}, State{Status: Running, RunID: "r9", Revision: 2, LastMessageID: "e", WorkID: "w", HeldReason: HeldNeedsReconciliation}},
		{"a refused stop stays known while the turn is held", Inputs{Tail: []conversation.Message{user, reply}, Revision: 2, HeldTurn: func() Held {
			return Held{WorkID: "w", RunID: "r", Reason: HeldNeedsReconciliation, StopState: StopRefused}
		}}, State{Status: Running, RunID: "r", Revision: 2, LastMessageID: "a", WorkID: "w", HeldReason: HeldNeedsReconciliation, StopState: StopRefused}},
		{"stopped, a command may finish", Inputs{Tail: []conversation.Message{user, reply}, Revision: 2, RunOutcome: func(string) Outcome { return Outcome{Kind: "run.cancelled", Known: true, CommandMayFinish: true} }}, State{Status: Stopped, RunID: "r", Revision: 2, LastMessageID: "a", PartialSaved: true, InterruptCause: CauseStoppedByPerson, StopState: StopCommandMayFinish}},
		{"stopped partial, a command may finish", Inputs{Tail: []conversation.Message{user, {ID: "a", RunID: "r", Role: conversation.RoleAssistant, Content: "x", Metadata: map[string]any{"interrupted": true}}}, Revision: 2, RunOutcome: func(string) Outcome { return Outcome{Kind: "run.cancelled", Known: true, CommandMayFinish: true} }}, State{Status: Stopped, RunID: "r", Revision: 2, LastMessageID: "a", PartialSaved: true, InterruptCause: CauseStoppedByPerson, StopState: StopCommandMayFinish}},
		{"nothing held reads the transcript", Inputs{Tail: []conversation.Message{user, reply}, Revision: 2, HeldTurn: func() Held { return Held{} }}, State{Status: Completed, RunID: "r", Revision: 2, LastMessageID: "a"}},
		{"active stream wins over a hold", Inputs{Active: true, ActiveRunID: "r2", Tail: []conversation.Message{user}, Revision: 1, HeldTurn: func() Held { t.Fatal("no hold lookup while a run streams"); return Held{} }}, State{Status: Running, RunID: "r2", Revision: 1, LastMessageID: "u"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Derive(tc.in); got != tc.want {
				t.Fatalf("Derive = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestDeriveCause(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 14, 0, 0, time.UTC)
	user := conversation.Message{ID: "u", Role: conversation.RoleUser, Content: "q", AuthorUserID: "usr_1"}
	reply := conversation.Message{ID: "a", RunID: "r", Role: conversation.RoleAssistant, Content: "partial", Timestamp: at.Add(-time.Minute)}
	stoppedReply := reply
	stoppedReply.Metadata = map[string]any{"interrupted": true}
	outcome := func(o Outcome) func(string) Outcome {
		o.Known, o.At = true, at
		return func(string) Outcome { return o }
	}
	latest := func(o Outcome) func() (string, Outcome) {
		o.Known, o.At = true, at
		return func() (string, Outcome) { return "r", o }
	}
	stamp := at.Format(time.RFC3339)
	cases := []struct {
		name   string
		in     Inputs
		status Status
		cause  Cause
		at, by string
	}{
		{"recovery turn", Inputs{Tail: []conversation.Message{user, {ID: RecoveryMessagePrefix + "r", Role: conversation.RoleSystem, Timestamp: at}}}, Interrupted, CauseServerRestart, stamp, ""},
		{"restart in the journal", Inputs{Tail: []conversation.Message{user, reply}, RunOutcome: outcome(Outcome{Kind: "run.cancelled", Reason: "server_restart"})}, Interrupted, CauseServerRestart, stamp, ""},
		{"person stopped, partial saved", Inputs{Tail: []conversation.Message{user, stoppedReply}, RunOutcome: outcome(Outcome{Kind: "run.cancelled"})}, Stopped, CauseStoppedByPerson, stamp, "usr_1"},
		{"person stopped, journal not read", Inputs{Tail: []conversation.Message{user, stoppedReply}}, Stopped, CauseStoppedByPerson, reply.Timestamp.Format(time.RFC3339), "usr_1"},
		{"agent stopped", Inputs{Tail: []conversation.Message{user, stoppedReply}, RunOutcome: outcome(Outcome{Kind: "run.cancelled", StopOrigin: "agent_stop"})}, Stopped, CauseContainerStopped, stamp, ""},
		{"runtime gone", Inputs{Tail: []conversation.Message{user, reply}, RunOutcome: outcome(Outcome{Kind: "run.cancelled", Reason: "recovered_runtime_absent", StopOrigin: "recovered_absence"})}, Interrupted, CauseRuntimeLost, stamp, ""},
		{"timeout without reply", Inputs{Tail: []conversation.Message{user}, LatestRun: latest(Outcome{Kind: "run.timeout"})}, Interrupted, CauseTimeout, stamp, ""},
		{"stopped before any reply", Inputs{Tail: []conversation.Message{user}, LatestRun: latest(Outcome{Kind: "run.cancelled"})}, Stopped, CauseStoppedByPerson, stamp, "usr_1"},
		{"completed has no cause", Inputs{Tail: []conversation.Message{user, reply}, RunOutcome: outcome(Outcome{Kind: "run.completed"})}, Completed, "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Derive(tc.in)
			if got.Status != tc.status || got.InterruptCause != tc.cause || got.InterruptedAt != tc.at || got.StoppedBy != tc.by {
				t.Fatalf("Derive = %+v, want status %s cause %q at %q by %q", got, tc.status, tc.cause, tc.at, tc.by)
			}
		})
	}
}
