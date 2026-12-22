package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestReadCrewFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.MkdirAll(filepath.Join(dir, "agent", "runs", "run-fixture", "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"agent/report.md": "report", "agent/config.json": "placeholder", "agent/runs/run-fixture/config.json": "fixture", "agent/runs/run-fixture/docs/config.json": "report"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("report.md", filepath.Join(dir, "agent/latest.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "agent", "report.md"), filepath.Join(dir, "agent", "absolute.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "agent"), filepath.Join(dir, "agent-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "agent", "config.json"), filepath.Join(dir, "agent", "shared-inode.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("runs/run-fixture/config.json", filepath.Join(dir, "agent/run-alias.json")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{name: "agent/report.md", body: "report"},
		{name: "agent/latest.md", body: "report"},
		{name: "agent/absolute.md", body: "report"},
		{name: "agent/config.json", code: 5},
		{name: "agent/runs/run-fixture/config.json", code: 5},
		{name: "agent/run-alias.json", code: 5},
		{name: "agent/runs/run-fixture/docs/config.json", body: "report"},
		{name: "agent-alias/config.json", code: 5},
		{name: "agent/shared-inode.json", code: 5},
		{name: "agent/missing.md", code: 4},
		{name: "agent", code: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := readCrewFile(root, dir, tc.name, []string{"config.json"}, &out); code != tc.code || out.String() != tc.body {
				t.Fatalf("code %d, body %q; want %d, %q", code, out.String(), tc.code, tc.body)
			}
		})
	}
}

func TestReadCrewFileHistoricalConfigParentIsFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.MkdirAll("agent/runs/prior", 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"agent/report.md", "agent/runs/prior/.codex"} {
		if err := root.WriteFile(name, []byte("ordinary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	code := readCrewFile(root, dir, "agent/report.md", []string{".codex/auth.json"}, &out)
	if code != 0 || out.String() != "ordinary" {
		t.Fatalf("report: code %d, body %q", code, out.String())
	}
}

func TestReadCrewFileUnresolvedConfigFailsClosed(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.MkdirAll("agent/runs/prior", 0700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("agent/report.md", []byte("ordinary"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink(".codex", "agent/runs/prior/.codex"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := readCrewFile(root, dir, "agent/report.md", []string{".codex/auth.json"}, &out)
	if code != 3 || out.Len() != 0 {
		t.Fatalf("unresolved config: code %d, bytes %d", code, out.Len())
	}
}

func TestReadPlainCrewFileRefusesLinks(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, d := range []string{"agent", "other"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{"agent/report.md": "report", "agent/config.json": "placeholder", "other/x.md": "other"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{"agent/file.md": "../other/x.md", "agent/absolute.md": filepath.Join(dir, "other/x.md"), "agent/folder": "../other"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(dir, "other/x.md"), filepath.Join(dir, "agent/hard.md")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"agent/report.md", "report", 0},
		{"agent/config.json", "", 5},
		{"agent/missing.md", "", 4},
		{"agent/file.md", "", 6},
		{"agent/absolute.md", "", 6},
		{"agent/folder/x.md", "", 6},
		{"agent/hard.md", "", 6},
	} {
		var out bytes.Buffer
		if code := readPlainCrewFile(root, dir, tc.name, []string{"config.json"}, &out); code != tc.code || out.String() != tc.body {
			t.Errorf("%s: code %d, body %q; want %d, %q", tc.name, code, out.String(), tc.code, tc.body)
		}
	}
	// The direct read serves hard links and says where a symbolic link leads.
	for name, target := range map[string]string{"agent/dangling.md": "none.md", "agent/out.md": "/etc/hosts"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"agent/report.md", "report", 0},
		{"agent/hard.md", "other", 0},
		{"agent/config.json", "", 5},
		{"agent/missing.md", "", 4},
		{"agent/file.md", "other/x.md", 6},
		{"agent/absolute.md", "other/x.md", 6},
		{"agent/folder/x.md", "other/x.md", 6},
		{"agent/dangling.md", "", 6},
		{"agent/out.md", "", 6},
	} {
		var out bytes.Buffer
		if code := readDirectCrewFile(root, dir, tc.name, []string{"config.json"}, &out); code != tc.code || out.String() != tc.body {
			t.Errorf("direct %s: code %d, body %q; want %d, %q", tc.name, code, out.String(), tc.code, tc.body)
		}
	}
}
