package chatrunstate

import (
	"testing"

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
		{"stopped reply", Inputs{Tail: []conversation.Message{user, reply}, Revision: 2, RunOutcome: cancelled}, State{Status: Stopped, RunID: "r", Revision: 2, LastMessageID: "a", PartialSaved: true}},
		{"empty stopped reply saves nothing", Inputs{Tail: []conversation.Message{user, {ID: "a", RunID: "r", Role: conversation.RoleAssistant}}, Revision: 2, RunOutcome: cancelled}, State{Status: Stopped, RunID: "r", Revision: 2, LastMessageID: "a"}},
		{"unanswered user without a run", Inputs{Tail: []conversation.Message{user}, Revision: 1}, State{Status: Idle, Revision: 1, LastMessageID: "u"}},
		{"unanswered native instruction", Inputs{Tail: []conversation.Message{{ID: "n", Role: conversation.RoleUser, NativeCraftInstruction: true}}, Revision: 1, LatestRun: func() (string, Outcome) { t.Fatal("no run lookup for an instruction"); return "", Outcome{} }}, State{Status: Idle, Revision: 1, LastMessageID: "n"}},
		{"recovery turn after a saved partial", Inputs{Tail: []conversation.Message{user, reply, {ID: RecoveryMessagePrefix + "r", Role: conversation.RoleSystem}}, Revision: 3}, State{Status: Interrupted, RunID: "r", Revision: 3, LastMessageID: RecoveryMessagePrefix + "r", PartialSaved: true}},
		{"system error turn closes the run", Inputs{Tail: []conversation.Message{user, {ID: "e", RunID: "r", Role: conversation.RoleSystem}}, Revision: 2}, State{Status: Completed, RunID: "r", Revision: 2, LastMessageID: "e"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Derive(tc.in); got != tc.want {
				t.Fatalf("Derive = %+v, want %+v", got, tc.want)
			}
		})
	}
}
