package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDatasetCheckGenerationSetsAsideStateOfOtherServerData(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "team-chat", "abc")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("full.lock", "")
	write("hire-open", "")
	r, err := datasetCheckGeneration(dir, "crew-1", now)
	if err != nil || r.Status != "CREATED" || r.Step != "local-state.team-chat" {
		t.Fatalf("first run: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "stale-20261130T150000Z", "hire-open")); err != nil {
		t.Fatal("unrecorded state was not set aside")
	}
	if _, err := os.Stat(filepath.Join(dir, "full.lock")); err != nil {
		t.Fatal("run lock moved")
	}

	write("hire-open", "")
	if r, err = datasetCheckGeneration(dir, "crew-1", now.Add(time.Hour)); err != nil || r.Status != "EXISTING" {
		t.Fatalf("same server data: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hire-open")); err != nil {
		t.Fatal("state of the same server data was moved")
	}

	if r, err = datasetCheckGeneration(dir, "crew-2", now.Add(2*time.Hour)); err != nil || r.Status != "CREATED" {
		t.Fatalf("restored server: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "stale-20261130T170000Z", "hire-open")); err != nil {
		t.Fatal("state of earlier server data was not set aside")
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, datasetGenerationFile)); string(raw) != "crew-2\n" {
		t.Fatalf("generation = %q", raw)
	}
	if _, err := datasetCheckGeneration(dir, "", now); err == nil {
		t.Fatal("accepted an unknown crew")
	}
}

func TestDatasetPrivateStateDirsCoverEveryStore(t *testing.T) {
	t.Setenv("HOME", seedStateTempDir(t))
	t.Setenv("XDG_CONFIG_HOME", seedStateTempDir(t))
	dirs, err := datasetPrivateStateDirs("https://dev.example.test", "ws", "/team")
	if err != nil || len(dirs) != 3 || dirs[0] != "/team" {
		t.Fatalf("dirs = %v, %v", dirs, err)
	}
	if filepath.Base(filepath.Dir(dirs[1])) != "inbox-producers" || filepath.Base(filepath.Dir(dirs[2])) != "dataset" {
		t.Fatalf("dirs = %v", dirs)
	}
}
