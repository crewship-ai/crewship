package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A migration stamped below the newest one the base ref already ships is
// applied out of order on every database that is past it, and the tools that
// reason about MAX(version) cannot see it. Nightlies shipped seven of these.
// The lint rejects a new one unless it is listed, with a reason, in the
// escape-hatch file.
func TestNewMigrationBelowBaseMaxRejected(t *testing.T) {
	dir := t.TempDir()
	const (
		older   = fileMigrationRoot + "/20260101000000_first.sql"
		newest  = fileMigrationRoot + "/20260105000000_newest.sql"
		late    = fileMigrationRoot + "/20260103000000_late_branch.sql"
		fresh   = fileMigrationRoot + "/20260106000000_fresh.sql"
		goEntry = "{version: 3, name: \"inline_only\"},"
	)
	initRepo(t, dir, map[string]string{
		migrationsFile: baseMigrateGo,
		older:          "CREATE TABLE one(id TEXT);\n",
		newest:         "CREATE TABLE five(id TEXT);\n",
	})
	t.Chdir(dir)
	write := func(rel, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rel, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Above the base max: allowed.
	write(fresh, "CREATE TABLE six(id TEXT);\n")
	if code, stderr := runLintHelper(t, dir); code != 0 {
		t.Fatalf("a migration stamped above the base max was rejected: %d\n%s", code, stderr)
	}

	// Below the base max, as a .sql file and as a Go registry entry.
	write(late, "CREATE TABLE three(id TEXT);\n")
	head := strings.Replace(baseMigrateGo, goEntry, goEntry+"\n\t{version: 4, name: \"go_late\"},", 1)
	write(migrationsFile, head)
	code, stderr := runLintHelper(t, dir)
	if code != 1 {
		t.Fatalf("back-dated migrations accepted: exit %d\n%s", code, stderr)
	}
	for _, want := range []string{
		"2 violation(s)",
		"v20260103000000 (20260103000000_late_branch.sql) is NEW but older than v20260105000000",
		"v4 (go_late) is NEW but older than v20260105000000",
		allowBackdatedFile,
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, stderr)
		}
	}

	// The escape hatch needs a reason.
	write(allowBackdatedFile, "20260103000000\n")
	if code, stderr := runLintHelper(t, dir); code != 2 || !strings.Contains(stderr, "has no reason") {
		t.Fatalf("an allow entry without a reason: exit %d\n%s", code, stderr)
	}

	// With reasons, both are let through; nothing else is.
	write(allowBackdatedFile, "# comment\n20260103000000 reviewed: touches a table no released build has\n4 fixture entry\n")
	if code, stderr := runLintHelper(t, dir); code != 0 {
		t.Fatalf("explicitly allowed back-dated migrations still rejected: %d\n%s", code, stderr)
	}
}
