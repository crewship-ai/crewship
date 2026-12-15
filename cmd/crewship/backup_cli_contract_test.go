//go:build !clionly

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// The exit-code contract of the backup commands: ok is 0, failed is 1 and a
// partial restore, partial drill or incomplete backup run is exitPartial —
// non-zero and distinct from failed.

// A partial restore is reported in full (result, incomplete list,
// attachments, environments, report id) and exits with exitPartial. Before,
// the CLI dropped all of it, printed "Restore complete" and exited 0.
func TestBackupRestoreRunE_PartialResultSurfaced(t *testing.T) {
	stub := covSetupCli5(t)
	covResetBackupRestoreFlags(t)
	stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, map[string]any{
		"restored_ws": "acme", "crews_count": 1, "rows_inserted": 10,
		"attachments_restored": 3, "attachments_missing": 2, "attachments_conflicts": 1,
		"incomplete": []map[string]any{{"kind": "attachment_missing", "detail": "chat files were not readable at backup time", "count": 2}},
		"environments": []map[string]any{
			{"crew": "ops", "result": "rebuilt", "reason": "layers missing", "unsafe": []string{"the Docker socket mount"}},
		},
		"result": "partial", "report_id": "rr_123",
	}))

	var err error
	out := covCaptureAll(t, func() {
		err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
	})
	if err == nil {
		t.Fatalf("a partial restore returned nil; output:\n%s", out)
	}
	if code := cli.ExitCodeFor(err); code != exitPartial {
		t.Fatalf("exit code = %d, want %d (err %v)", code, exitPartial, err)
	}
	if !strings.Contains(err.Error(), "rr_123") {
		t.Errorf("error should name the report; got %v", err)
	}
	for _, want := range []string{
		"Restore finished with gaps",
		"Result: partial (report rr_123)",
		"attachment_missing ×2",
		"2 attachment file(s) are not in this bundle",
		"1 attachment file(s) were left alone",
		"Attachment files: 3 restored",
		"Environment ops: rebuilt — layers missing",
		"the Docker socket mount",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Restore complete") {
		t.Errorf("a partial restore must not read as complete:\n%s", out)
	}
}

// -f json writes the server's whole response on stdout, and the partial exit
// code still applies.
func TestBackupRestoreRunE_FormatJSONWritesResponse(t *testing.T) {
	stub := covSetupCli5(t)
	covResetBackupRestoreFlags(t)
	flagFormat = "json"
	stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, map[string]any{
		"restored_ws": "acme", "rows_inserted": 10, "attachments_missing": 1,
		"incomplete": []map[string]any{{"kind": "attachment_missing", "detail": "x", "count": 1}},
		"result":     "partial", "report_id": "rr_9", "some_future_field": "kept",
	}))

	var err error
	stdout := covCaptureStdoutCli5(t, func() {
		err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
	})
	if cli.ExitCodeFor(err) != exitPartial {
		t.Fatalf("exit code = %d, want %d (err %v)", cli.ExitCodeFor(err), exitPartial, err)
	}
	var doc map[string]any
	if jerr := json.Unmarshal([]byte(stdout), &doc); jerr != nil {
		t.Fatalf("stdout is not JSON (%v):\n%s", jerr, stdout)
	}
	if doc["result"] != "partial" || doc["report_id"] != "rr_9" || doc["attachments_missing"] != float64(1) || doc["some_future_field"] != "kept" {
		t.Fatalf("json = %v", doc)
	}
	if inc, _ := doc["incomplete"].([]any); len(inc) != 1 {
		t.Fatalf("incomplete = %v", doc["incomplete"])
	}
}

// An ok result exits 0 and says so.
func TestBackupRestoreRunE_OKResultExitsZero(t *testing.T) {
	stub := covSetupCli5(t)
	covResetBackupRestoreFlags(t)
	stub.OnPost("/api/v1/admin/backups/restore", clitest.JSONResponse(200, map[string]any{
		"restored_ws": "acme", "crews_count": 1, "rows_inserted": 10, "result": "ok", "report_id": "rr_1",
	}))
	var err error
	out := covCaptureAll(t, func() {
		err = backupRestoreCmd.RunE(backupRestoreCmd, []string{"/b.tar"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "Restore complete") || !strings.Contains(out, "Result: ok (report rr_1)") {
		t.Errorf("output:\n%s", out)
	}
}

func TestRestoreOutcomeError(t *testing.T) {
	for _, tc := range []struct {
		result string
		dry    bool
		code   int
	}{
		{"", false, cli.ExitOK},
		{"ok", false, cli.ExitOK},
		{"partial", false, exitPartial},
		{"partial", true, exitPartial},
		{"failed", false, cli.ExitGeneric},
	} {
		if got := cli.ExitCodeFor(restoreOutcomeError(tc.result, "rr", 1, tc.dry)); got != tc.code {
			t.Errorf("restoreOutcomeError(%q, dry=%v) exit = %d, want %d", tc.result, tc.dry, got, tc.code)
		}
	}
}

// `backup verify -f json` writes the verdict and its fields to stdout (it
// wrote nothing before), and an invalid bundle still exits non-zero.
func TestBackupVerify_FormatJSONWritesFields(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	covSetupCli6(t, stub)
	flagFormat = "json"
	stub.OnGet("/api/v1/admin/backups/verify", clitest.JSONResponse(200, map[string]any{
		"valid": true, "size_bytes": 2048, "error": "",
		"completeness_checked": false, "completeness_skip_reason": "bundle is encrypted",
		"table_row_count_mismatches": []any{}, "scope_shortfalls": []any{},
	}))
	stdout, err := covCaptureStdoutCli6(t, func() error {
		return backupVerifyCmd.RunE(backupVerifyCmd, []string{"/srv/backups/x.tar.zst"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	var doc map[string]any
	if jerr := json.Unmarshal([]byte(stdout), &doc); jerr != nil {
		t.Fatalf("stdout is not JSON (%v):\n%q", jerr, stdout)
	}
	for _, k := range []string{"valid", "size_bytes", "error", "completeness_checked", "completeness_skip_reason", "table_row_count_mismatches", "scope_shortfalls"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("json lacks %q: %v", k, doc)
		}
	}
	if doc["valid"] != true || doc["completeness_skip_reason"] != "bundle is encrypted" {
		t.Errorf("json = %v", doc)
	}
}

func TestBackupVerify_FormatJSONInvalidExitsNonZero(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	covSetupCli6(t, stub)
	flagFormat = "json"
	stub.OnGet("/api/v1/admin/backups/verify", clitest.JSONResponse(200, map[string]any{
		"valid": false, "error": "checksum mismatch",
	}))
	stdout, err := covCaptureStdoutCli6(t, func() error {
		return backupVerifyCmd.RunE(backupVerifyCmd, []string{"b.tar.zst"})
	})
	if err == nil || !strings.Contains(err.Error(), "bundle verification failed") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(stdout, "checksum mismatch") {
		t.Errorf("stdout should carry the verdict:\n%s", stdout)
	}
}

func covResetRestoreChecksFlags(t *testing.T) {
	t.Helper()
	for _, c := range []string{"identity", "passphrase-file", "as-workspace", "as-crew"} {
		covSetFlagCli5(t, adminInstanceBackupsRestoreChecksCmd, c, "")
	}
	covSetFlagCli5(t, adminInstanceBackupsRestoreChecksCmd, "target", "empty_server")
	covSetFlagCli5(t, adminInstanceBackupsCheckCmd, "identity", "")
	covSetFlagCli5(t, adminInstanceBackupsCheckCmd, "passphrase-file", "")
}

// A failed space/format/runtime/conflicts check exits non-zero after the
// report is printed, so `restore-checks … && restore …` stops.
func TestRestoreChecks_FailExitsNonZero(t *testing.T) {
	stub := covSetupCli5(t)
	covResetRestoreChecksFlags(t)
	stub.OnPost("/api/v1/admin/instance/backups/restore/checks", clitest.JSONResponse(200, map[string]any{
		"space":     map[string]any{"ok": false, "need_bytes": 100, "free_bytes": 10},
		"format":    map[string]any{"ok": true, "version": 4},
		"runtime":   map[string]any{"ok": true, "detail": "Docker is available"},
		"conflicts": map[string]any{"ok": true, "detail": "empty server"},
	}))
	var err error
	out := covCaptureAll(t, func() {
		err = adminInstanceBackupsRestoreChecksCmd.RunE(adminInstanceBackupsRestoreChecksCmd, []string{"/b.tar.zst"})
	})
	if err == nil || !strings.Contains(err.Error(), "restore checks failed: space") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if !strings.Contains(out, "FAIL space") {
		t.Errorf("report not printed before the failure:\n%s", out)
	}

	// All four passing exits 0.
	stub.OnPost("/api/v1/admin/instance/backups/restore/checks", clitest.JSONResponse(200, map[string]any{
		"space":     map[string]any{"ok": true},
		"format":    map[string]any{"ok": true, "version": 4},
		"runtime":   map[string]any{"ok": true},
		"conflicts": map[string]any{"ok": true},
	}))
	covCaptureAll(t, func() {
		err = adminInstanceBackupsRestoreChecksCmd.RunE(adminInstanceBackupsRestoreChecksCmd, []string{"/b.tar.zst"})
	})
	if err != nil {
		t.Fatalf("passing checks returned %v", err)
	}
}

func writeTestIdentityFile(t *testing.T) (string, string) {
	t.Helper()
	id, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "ops.key")
	content := "# created: 2026-12-10\n# public key: " + id.Recipient().String() + "\n" + id.String() + "\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p, id.String()
}

// Only the parsed identity travels, not the file's comments.
func TestAdminInstanceBackupsCheck_SendsOnlyIdentityLine(t *testing.T) {
	stub := covSetupCli5(t)
	covResetRestoreChecksFlags(t)
	keyFile, key := writeTestIdentityFile(t)
	covSetFlagCli5(t, adminInstanceBackupsCheckCmd, "identity", keyFile)
	stub.OnPost("/api/v1/admin/instance/backups/bundles/check", clitest.JSONResponse(200, map[string]any{
		"ok": true, "proof_level": 2, "detail": "fine",
	}))
	var err error
	covCaptureAll(t, func() {
		err = adminInstanceBackupsCheckCmd.RunE(adminInstanceBackupsCheckCmd, []string{"/b.tar.zst"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	calls := stub.CallsFor("POST", "/api/v1/admin/instance/backups/bundles/check")
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	var body map[string]any
	clitest.MustDecodeJSONBody(calls[0].Body, &body)
	if body["identity"] != key+"\n" {
		t.Fatalf("identity sent = %q, want only the key line", body["identity"])
	}
}

// The transport pre-flight runs before a key is sent: a broken --server is
// refused and nothing is posted.
func TestAdminInstanceBackupsCheck_IdentityPreflightBeforeSend(t *testing.T) {
	stub := covSetupCli5(t)
	covResetRestoreChecksFlags(t)
	keyFile, _ := writeTestIdentityFile(t)
	covSetFlagCli5(t, adminInstanceBackupsCheckCmd, "identity", keyFile)
	cliCfg.Server = "http://" // host-less: the pre-flight must block
	var err error
	covCaptureAll(t, func() {
		err = adminInstanceBackupsCheckCmd.RunE(adminInstanceBackupsCheckCmd, []string{"/b.tar.zst"})
	})
	if err == nil || !strings.Contains(err.Error(), "missing a host") {
		t.Fatalf("err = %v, want the pre-flight refusal", err)
	}
	if n := len(stub.CallsFor("POST", "/api/v1/admin/instance/backups/bundles/check")); n != 0 {
		t.Fatalf("the key was posted %d time(s) despite the pre-flight", n)
	}
}

// A file with no identity in it is refused locally.
func TestAdminInstanceBackupsCheck_IdentityFileWithoutKey(t *testing.T) {
	stub := covSetupCli5(t)
	covResetRestoreChecksFlags(t)
	p := filepath.Join(t.TempDir(), "empty.key")
	if err := os.WriteFile(p, []byte("# nothing here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	covSetFlagCli5(t, adminInstanceBackupsCheckCmd, "identity", p)
	var err error
	covCaptureAll(t, func() {
		err = adminInstanceBackupsCheckCmd.RunE(adminInstanceBackupsCheckCmd, []string{"/b.tar.zst"})
	})
	if err == nil || !strings.Contains(err.Error(), "--identity") {
		t.Fatalf("err = %v", err)
	}
	if n := len(stub.CallsFor("POST", "/api/v1/admin/instance/backups/bundles/check")); n != 0 {
		t.Fatalf("posted %d time(s)", n)
	}
}

// `backups run --wait` / `run-status`: failed beats incomplete, incomplete
// exits exitPartial, done exits 0.
func TestRunsFailed_IncompleteIsPartial(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []string
		code     int
	}{
		{"done", []string{"done"}, cli.ExitOK},
		{"incomplete", []string{"done", "incomplete"}, exitPartial},
		{"failed wins", []string{"incomplete", "failed"}, cli.ExitGeneric},
		{"skipped", []string{"skipped"}, cli.ExitGeneric},
	} {
		runs := make([]backupRunRow, 0, len(tc.statuses))
		for i, s := range tc.statuses {
			runs = append(runs, backupRunRow{ID: "br_" + string(rune('a'+i)), Status: s})
		}
		if got := cli.ExitCodeFor(runsFailed(runs)); got != tc.code {
			t.Errorf("%s: exit = %d, want %d", tc.name, got, tc.code)
		}
	}
}

func TestServiceVolumePartialExit(t *testing.T) {
	guardCLIState(t)
	for _, step := range []string{"create", "check", "failed-check"} {
		t.Run(step, func(t *testing.T) {
			stub := covSetupCli5(t)
			gaps := []map[string]any{{"kind": "service_volume_missing", "detail": "postgres/pgdata", "count": 1}}
			cmd, args := adminInstanceBackupsCheckCmd, []string{"/b.tar.zst"}
			if step == "create" {
				cmd, args = backupCreateCmd, nil
				covResetBackupCreateFlags(t)
				covSetFlagCli5(t, cmd, "recipient", "age1qqqqqqqq")
				stub.OnPost("/api/v1/admin/backups", clitest.JSONResponse(200, map[string]any{"path": "/b.tar.zst", "incomplete": gaps}))
			} else {
				covResetRestoreChecksFlags(t)
				stub.OnPost("/api/v1/admin/instance/backups/bundles/check", clitest.JSONResponse(200, map[string]any{"ok": step == "check", "absent": gaps}))
			}
			var err error
			out := covCaptureAll(t, func() { err = cmd.RunE(cmd, args) })
			if err == nil || !strings.Contains(out, "postgres/pgdata") || (cli.ExitCodeFor(err) == exitPartial) != (step != "failed-check") {
				t.Fatalf("err=%v output=%q", err, out)
			}
		})
	}
}

func TestBackupGapCountsAndLegacyReceipt(t *testing.T) {
	guardCLIState(t)
	for _, step := range []string{"create", "check"} {
		for _, legacy := range []bool{false, true} {
			name := step
			if legacy {
				name += "-legacy"
			}
			t.Run(name, func(t *testing.T) {
				stub := covSetupCli5(t)
				cmd, args := adminInstanceBackupsCheckCmd, []string{"/b.tar.zst"}
				route, field := "/api/v1/admin/instance/backups/bundles/check", "absent"
				if step == "create" {
					cmd, args = backupCreateCmd, nil
					route, field = "/api/v1/admin/backups", "incomplete"
					covResetBackupCreateFlags(t)
					covSetFlagCli5(t, cmd, "recipient", "age1qqqqqqqq")
				} else {
					covResetRestoreChecksFlags(t)
				}
				response := map[string]any{"ok": true, "path": "/b.tar.zst"}
				if !legacy {
					response[field] = []map[string]any{{"kind": "attachment_missing", "count": 3}, {"kind": "file_unreadable", "count": 2}}
				}
				stub.OnPost(route, clitest.JSONResponse(200, response))
				var err error
				covCaptureAll(t, func() { err = cmd.RunE(cmd, args) })
				if legacy {
					if err != nil {
						t.Fatalf("legacy response: %v", err)
					}
				} else if err == nil || cli.ExitCodeFor(err) != exitPartial || !strings.Contains(err.Error(), "5 gap(s)") {
					t.Fatalf("wanted five gaps and exit 10, got %v", err)
				}
			})
		}
	}
}
