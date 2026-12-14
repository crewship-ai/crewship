package main

import (
	"strings"
	"testing"
)

// run-status and run --wait exit 10 for an incomplete run (runsFailed); the
// help must say so, or a script author reads "non-zero only on failure".
func TestBackupRunHelpNamesIncompleteExit(t *testing.T) {
	for name, long := range map[string]string{
		"run-status": adminInstanceBackupsRunStatusCmd.Long,
		"run":        adminInstanceBackupsRunCmd.Long,
	} {
		if !strings.Contains(long, "10") || !strings.Contains(long, "incomplete") {
			t.Errorf("%s help does not mention exit 10 for an incomplete run:\n%s", name, long)
		}
	}
}
