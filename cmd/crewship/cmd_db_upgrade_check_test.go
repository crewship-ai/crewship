//go:build !clionly

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
)

func TestUpgradeCheckReader(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private-path.db")
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0"); err != nil {
		t.Fatal(err)
	}
	if err := database.MigrateBefore(ctx, writer, slog.New(slog.DiscardHandler), "chat_start_queued_item"); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(`PRAGMA wal_checkpoint(TRUNCATE);
 INSERT INTO workspaces(id,name,slug) VALUES('private-id','private-name','private-slug');
 INSERT INTO agents(id,workspace_id,name,slug,webhook_secret) VALUES('a','private-id','test','a','private-secret')`); err != nil {
		t.Fatal(err)
	}
	read := func(suffix string) []byte {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if bytes.Contains(read(""), []byte("private-secret")) || !bytes.Contains(read("-wal"), []byte("private-secret")) {
		t.Fatal("fixture is not WAL-only")
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0640); err != nil {
			t.Fatal(err)
		}
	}
	before, wal := read(""), read("-wal")
	report := inspectUpgrade(ctx, path, false)
	if err := upgradeOutcome(report); err != nil {
		t.Fatalf("%v: %+v", err, report)
	}
	encoded, _ := json.Marshal(report)
	if bytes.Contains(encoded, []byte("private-")) || !bytes.Contains(encoded, []byte("agent_webhooks")) {
		t.Fatal("missing WAL finding or unsafe output")
	}
	db, err := openUpgradeReader(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE forbidden(x)"); err == nil {
		t.Fatal("write allowed")
	}
	db.Close()
	if !bytes.Equal(before, read("")) || !bytes.Equal(wal, read("-wal")) {
		t.Fatal("source changed")
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0640 {
			t.Fatal("permissions changed")
		}
	}
	if inspectUpgrade(ctx, path, true).Complete {
		t.Fatal("immutable accepted a live WAL")
	}
	writer.Close()
	if !inspectUpgrade(ctx, path, true).Complete {
		t.Fatal("detached clean copy unreadable")
	}
	for _, missing := range []string{"both", "-shm", "-wal"} {
		dir := t.TempDir()
		copyPath := filepath.Join(dir, "private.db")
		if err := os.WriteFile(copyPath, read(""), 0400); err != nil {
			t.Fatal(err)
		}
		if missing != "both" {
			companion := "-wal"
			if missing == "-wal" {
				companion = "-shm"
			}
			if err := os.WriteFile(copyPath+companion, make([]byte, 32768), 0400); err != nil {
				t.Fatal(err)
			}
		}
		files, _ := os.ReadDir(dir)
		r := inspectUpgrade(ctx, copyPath, false)
		after, _ := os.ReadDir(dir)
		if r.Complete || len(files) != len(after) {
			t.Fatalf("missing %s: unexpected open or sidecar creation", missing)
		}
	}
}

func TestUpgradeCheckOutcome(t *testing.T) {
	for _, tc := range []struct {
		complete, blocked bool
		want              int
	}{{true, false, cli.ExitOK}, {false, false, cli.ExitGeneric}, {true, true, cli.ExitConflict}, {false, true, cli.ExitConflict}} {
		err := upgradeOutcome(database.UpgradeCheck{Complete: tc.complete, Blocked: tc.blocked})
		if cli.ExitCodeFor(err) != tc.want {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	path := filepath.Join(t.TempDir(), "private-secret.db")
	data, _ := json.Marshal(inspectUpgrade(t.Context(), path, false))
	if strings.Contains(string(data), "private-") {
		t.Fatal("raw driver error exposed")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("missing database created")
	}
}
