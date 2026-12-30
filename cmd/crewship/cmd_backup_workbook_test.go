package main

import (
	"strings"
	"testing"
)

// --discard-workbooks is the CLI equivalent of the API's discard_workbooks:
// it acknowledges that a replace restore destroys the target's workbooks. It
// means nothing without --replace, which this version refuses.
func TestBackupRestoreRunE_DiscardWorkbooks(t *testing.T) {
	stub := covSetupCli5(t)
	covResetBackupRestoreFlags(t)
	covSetFlagCli5(t, backupRestoreCmd, "discard-workbooks", "true")
	var err error
	covCaptureAll(t, func() { err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/backups/ws.tar"}) })
	if err == nil || !strings.Contains(err.Error(), "--discard-workbooks") {
		t.Fatalf("--discard-workbooks without --replace = %v, want refusal", err)
	}
	if calls := stub.CallsFor("POST", "/api/v1/admin/backups/restore"); len(calls) != 0 {
		t.Fatalf("refused flag combination reached the server: %d calls", len(calls))
	}

	// Nothing can be replaced in this version, acknowledged or not.
	covSetFlagCli5(t, backupRestoreCmd, "replace", "true")
	covCaptureAll(t, func() { err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/backups/ws.tar"}) })
	if err == nil || !strings.Contains(err.Error(), "cannot be replaced") {
		t.Fatalf("--replace --discard-workbooks = %v, want refusal", err)
	}
	if calls := stub.CallsFor("POST", "/api/v1/admin/backups/restore"); len(calls) != 0 {
		t.Fatalf("a refused replace reached the server: %d calls", len(calls))
	}
}
