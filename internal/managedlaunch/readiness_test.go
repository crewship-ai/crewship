package managedlaunch

import (
	"strings"
	"testing"
)

func TestReadinessSummary(t *testing.T) {
	if got := (&Readiness{State: Supported}).Summary(); !strings.Contains(got, "crew container") {
		t.Fatal(got)
	}
	// Older servers still answer blocked; clients keep showing their reason.
	if got := (&Readiness{State: Blocked, Reasons: []string{"old server"}}).Summary(); !strings.Contains(got, "blocked") || !strings.Contains(got, "old server") {
		t.Fatal(got)
	}
	if !WithTools("CODEX_CLI", "CODING") || WithTools("CODEX_CLI", "MINIMAL") || WithTools("CLAUDE_CODE", "FULL") {
		t.Fatal("tool selection")
	}
}
