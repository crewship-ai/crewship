//go:build !clionly

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// --allow-plaintext-legacy is the only way the CLI asks the server to read
// a bundle that claims to be unencrypted; without it the field is not sent.
func TestBackupRestoreRunE_AllowPlaintextLegacyFlag(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct {
		name string
		flag string
		want any
	}{
		{"not set", "false", nil},
		{"set", "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := covSetupCli5(t)
			covResetBackupRestoreFlags(t)
			covSetFlagCli5(t, backupRestoreCmd, "allow-plaintext-legacy", tc.flag)
			stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, map[string]any{
				"restored_ws": "acme", "result": "ok",
			}))
			var err error
			out := covCaptureAll(t, func() {
				err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
			})
			if err != nil {
				t.Fatalf("RunE: %v\n%s", err, out)
			}
			var body map[string]any
			clitest.MustDecodeJSONBody(stub.CallsFor("POST", "/api/v1/admin/backups/restore")[0].Body, &body)
			if body["allow_plaintext_legacy"] != tc.want {
				t.Fatalf("allow_plaintext_legacy = %v, want %v (body %v)", body["allow_plaintext_legacy"], tc.want, body)
			}
		})
	}
}

// Users the restore created, instance roles it did not grant, rows it kept
// revoked, environments it rebuilds and migrations it re-applied are each
// printed, and -f json carries them unchanged.
func TestBackupRestoreRunE_PrintsIdentityAndRepairs(t *testing.T) {
	guardCLIState(t)
	resp := map[string]any{
		"restored_ws": "acme", "crews_count": 1, "rows_inserted": 10,
		"users_created": 2, "instance_roles_dropped": 1,
		"rights_not_restored": map[string]int{"workspace_members": 4},
		"switched_off":        3, "work_ended": 5,
		"revoked_rows_kept":    map[string]any{"pipeline_webhooks": 1, "credentials": 2},
		"environment_rebuilds": []string{"ops", "research"},
		"migration_replays":    []int{412, 415},
		"result":               "ok", "report_id": "rr_7",
		"artifacts_kept": 3, "artifacts_renamed": []string{"plan-restored"},
		"changes": []map[string]any{{"what": "Hooks", "state": "off", "count": 2, "names": []string{"run.failed"}, "next": "Turn the hook on in the settings."}},
	}

	t.Run("human", func(t *testing.T) {
		stub := covSetupCli5(t)
		covResetBackupRestoreFlags(t)
		stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, resp))
		var err error
		out := covCaptureAll(t, func() {
			err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
		})
		if err != nil {
			t.Fatalf("RunE: %v\n%s", err, out)
		}
		for _, want := range []string{
			"2 person(s) from the bundle had no account here. They were added suspended",
			"1 of them carried an instance role in the bundle",
			"3 schedule(s), webhook(s) and automation(s) came back switched off",
			"Start again those that are still needed",
			"3 artifact(s) of the backup are here already and stay as they are. Nothing from the backup was added to them.",
			"came back under a new one: plan-restored",
			"What did not come back as it was:",
			"Hooks: 2 off (run.failed, …). Turn the hook on in the settings.",
			"Kept revoked: 3 bundle row(s) across credentials (2), pipeline_webhooks (1)",
			"Crews that rebuild their environment on next start",
			"ops, research",
			"they were re-applied to the restored rows: 412, 415",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("dry run wording", func(t *testing.T) {
		stub := covSetupCli5(t)
		covResetBackupRestoreFlags(t)
		covSetFlagCli5(t, backupRestoreCmd, "dry-run", "true")
		// A preview reports planned repairs and gaps, without the counts
		// produced by inserting accounts or sending invitations.
		stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, map[string]any{
			"restored_ws": "acme", "crews_count": 1, "rows_inserted": 10,
			"result": "partial", "report_id": "rr_preview",
			"artifacts_kept": 3, "changes": resp["changes"], "migration_replays": []int{412, 415},
			"rights_not_restored": map[string]int{"workspace_members": 4}, "invitations_waiting": 0,
			"switched_off": 3, "work_ended": 5,
			"dropped_crew_filesystems": []string{"design"},
			"columns_dropped":          2, "dropped_columns": []map[string]any{{"table": "crews", "column": "retired_at", "rows": 2}},
			"attachments_conflicts": 1,
			"incomplete":            []map[string]any{{"kind": "attachment_conflict", "count": 1, "detail": "A different file is already present."}},
		}))
		var err error
		out := covCaptureAll(t, func() {
			err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
		})
		if err == nil || cli.ExitCodeFor(err) != exitPartial || !strings.Contains(err.Error(), "would be partial") || !strings.Contains(err.Error(), "rr_preview") {
			t.Fatalf("want a partial preview with its report, got %v\n%s", err, out)
		}
		for _, unwanted := range []string{
			"0 of the bundle", "came back switched off", "Start again", "Turn on those",
			"Start each with", "were added suspended", "were not restored", "A dry run writes nothing", "did NOT land", "could not report",
		} {
			if strings.Contains(out, unwanted) {
				t.Errorf("unexpected %q in dry-run output:\n%s", unwanted, out)
			}
		}
		for _, want := range []string{
			"2 value(s) in this bundle would be dropped", "primary key would not be restored", "they would be re-applied",
			"Nothing from the backup would be added", "What would not come back as it was:",
			"4 workspace membership(s)", "3 schedule(s), webhook(s) and automation(s) would be switched off",
			"5 run(s), mission(s) and queued task(s) would not resume", "Would not be restored (1 gap(s))",
			"attachment_conflict ×1", "After a restore", "design", "1 attachment file(s) would be left alone",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in dry-run output:\n%s", want, out)
			}
		}
	})

	t.Run("nothing to report prints nothing", func(t *testing.T) {
		stub := covSetupCli5(t)
		covResetBackupRestoreFlags(t)
		stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, map[string]any{
			"restored_ws": "acme", "users_created": 0, "revoked_rows_kept": nil,
			"environment_rebuilds": []string{}, "migration_replays": []int{}, "result": "ok",
		}))
		out := covCaptureAll(t, func() {
			_ = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
		})
		for _, unwanted := range []string{"person(s) from the bundle", "stay as they are", "come back as it was", "Kept revoked", "rebuild their environment", "re-applied"} {
			if strings.Contains(out, unwanted) {
				t.Errorf("printed %q with nothing to report:\n%s", unwanted, out)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		stub := covSetupCli5(t)
		covResetBackupRestoreFlags(t)
		flagFormat = "json"
		stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, resp))
		var err error
		stdout := covCaptureStdoutCli5(t, func() {
			err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
		})
		if err != nil {
			t.Fatalf("RunE: %v", err)
		}
		var doc map[string]any
		if jerr := json.Unmarshal([]byte(stdout), &doc); jerr != nil {
			t.Fatalf("stdout is not JSON (%v):\n%s", jerr, stdout)
		}
		if doc["users_created"] != float64(2) || doc["instance_roles_dropped"] != float64(1) {
			t.Fatalf("json = %v", doc)
		}
		if kept, _ := doc["revoked_rows_kept"].(map[string]any); kept["credentials"] != float64(2) {
			t.Fatalf("revoked_rows_kept = %v", doc["revoked_rows_kept"])
		}
		if r, _ := doc["environment_rebuilds"].([]any); len(r) != 2 {
			t.Fatalf("environment_rebuilds = %v", doc["environment_rebuilds"])
		}
		if r, _ := doc["migration_replays"].([]any); len(r) != 2 {
			t.Fatalf("migration_replays = %v", doc["migration_replays"])
		}
	})
}

// restore-checks prints the schema check, names the migrations this server
// does not know, and fails on it; a server that predates the check (no
// schema field) is not failed for it.
func TestRestoreChecks_SchemaCheck(t *testing.T) {
	stub := covSetupCli5(t)
	covResetRestoreChecksFlags(t)
	stub.OnPost("/api/v1/admin/instance/backups/restore/checks", clitest.JSONResponse(200, map[string]any{
		"space":     map[string]any{"ok": true},
		"format":    map[string]any{"ok": true, "version": 4},
		"schema":    map[string]any{"ok": false, "detail": "the bundle was written by a newer Crewship", "unknown": []int{9001, 9002}},
		"runtime":   map[string]any{"ok": true},
		"conflicts": map[string]any{"ok": true},
	}))
	var err error
	out := covCaptureAll(t, func() {
		err = adminInstanceBackupsRestoreChecksCmd.RunE(adminInstanceBackupsRestoreChecksCmd, []string{"/b.tar.zst"})
	})
	if err == nil || !strings.Contains(err.Error(), "restore checks failed: schema") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	for _, want := range []string{"FAIL schema     the bundle was written by a newer Crewship", "migration(s) 9001, 9002"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}

	stub.OnPost("/api/v1/admin/instance/backups/restore/checks", clitest.JSONResponse(200, map[string]any{
		"space":     map[string]any{"ok": true},
		"format":    map[string]any{"ok": true, "version": 4},
		"schema":    map[string]any{"ok": true, "detail": "this Crewship knows all 3 migration(s) the bundle records"},
		"runtime":   map[string]any{"ok": true},
		"conflicts": map[string]any{"ok": true},
	}))
	out = covCaptureAll(t, func() {
		err = adminInstanceBackupsRestoreChecksCmd.RunE(adminInstanceBackupsRestoreChecksCmd, []string{"/b.tar.zst"})
	})
	if err != nil {
		t.Fatalf("passing checks returned %v\n%s", err, out)
	}
	if !strings.Contains(out, "ok   schema     this Crewship knows all 3 migration(s)") {
		t.Errorf("passing schema check not printed:\n%s", out)
	}
}
