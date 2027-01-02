package orchestrator

import (
	"slices"
	"strconv"
	"testing"
)

// argAfter returns the argv element immediately following the first occurrence
// of flag, or "" if the flag is absent / trailing.
func argAfter(argv []string, flag string) string {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func TestClaudeInteractiveTurns(t *testing.T) {
	req := AgentRunRequest{InteractiveChat: true, UserMessage: "check progress"}
	cmd := (claudeCodeAdapter{}).BuildCommand(req)
	if slices.Contains(cmd, "--max-turns") || !slices.Contains(cmd, req.UserMessage) {
		t.Fatal("unexpected turn limit or missing prompt")
	}
}

func TestClaudeBackgroundTurns(t *testing.T) {
	for _, req := range []AgentRunRequest{{}, {ChatID: "sample"}} {
		if cmd := (claudeCodeAdapter{}).BuildCommand(req); slices.Contains(cmd, "--max-turns") {
			t.Fatalf("a background run nobody capped is capped: %v", cmd)
		}
	}
}

func TestClaudeAdapter_MaxTurns(t *testing.T) {
	adapter := claudeCodeAdapter{}

	cases := []struct {
		name string
		req  AgentRunRequest
		want int
	}{
		{"chat override", AgentRunRequest{InteractiveChat: true, MaxTurns: 7}, 7},
		{"routine cap honored", AgentRunRequest{MaxTurns: RoutineMaxTurns}, RoutineMaxTurns},
		{"explicit override honored", AgentRunRequest{MaxTurns: 7}, 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := argAfter(adapter.BuildCommand(tc.req), "--max-turns")
			if got != strconv.Itoa(tc.want) {
				t.Fatalf("--max-turns = %q, want %q", got, strconv.Itoa(tc.want))
			}
		})
	}
}
