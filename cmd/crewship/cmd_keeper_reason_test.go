package main

import (
	"strings"
	"testing"
)

// The verdict comes without what the judge wrote, and the command says so.
func TestKeeperReviewSaysThatTheReasonIsNotShown(t *testing.T) {
	startReviewMock(t)
	resetKeeperReviewFlags(t)
	out, err := captureStdout(t, func() error { return keeperReviewRunCmd.RunE(keeperReviewRunCmd, []string{"behavior"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "ALLOW") || !strings.Contains(out, "The reason is not shown.") || strings.Contains(out, "nothing alarming") {
		t.Errorf("printed %q", out)
	}
}
