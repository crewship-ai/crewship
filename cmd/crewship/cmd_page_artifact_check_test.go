package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func appFolder(t *testing.T, files map[string]string) string {
	t.Helper()
	folder := t.TempDir()
	for name, content := range files {
		target := filepath.Join(folder, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return folder
}

const checkedApp = `{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"hero","title":"H","image":{"file":"photos/a.jpg","alt":"A"}}]}]}`

func TestPageArtifactCheckNeedsNoServer(t *testing.T) {
	stub := pageStub(t)
	folder := appFolder(t, map[string]string{"app.json": checkedApp, "photos/a.jpg": "x"})
	out, err := runParityArtifact(t, newPageArtifactCommand, "check", folder)
	if err != nil || !strings.Contains(out, "app.json is valid") || strings.Contains(out, "warning") {
		t.Fatalf("%v %s", err, out)
	}
	if calls := stub.Calls(); len(calls) != 0 {
		t.Fatalf("the check called the server: %v", calls)
	}
}

func TestPageArtifactCheckReportsProblems(t *testing.T) {
	_ = pageStub(t)
	missing := appFolder(t, map[string]string{"app.json": checkedApp})
	out, err := runParityArtifact(t, newPageArtifactCommand, "check", missing)
	if err != nil || !strings.Contains(out, `warning  screens[0].blocks[0].image.file: "photos/a.jpg" is not attached`) {
		t.Fatalf("missing file: %v %s", err, out)
	}

	// A link that leaves the folder is not a file of the App.
	outside := filepath.Join(t.TempDir(), "a.jpg")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(missing, "photos"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(missing, "photos", "a.jpg")); err != nil {
		t.Fatal(err)
	}
	if out, _ = runParityArtifact(t, newPageArtifactCommand, "check", missing); !strings.Contains(out, "is not attached") {
		t.Fatalf("link counted as a file: %s", out)
	}

	invalid := appFolder(t, map[string]string{"app.json": strings.Replace(checkedApp, `"hero"`, `"heroe"`, 1)})
	out, err = runParityArtifact(t, newPageArtifactCommand, "check", invalid)
	if err == nil || cli.ExitCodeFor(err) != cli.ExitValidation || !strings.Contains(out, `error    screens[0].blocks[0].type: unknown value "heroe"`) {
		t.Fatalf("invalid: %v %s", err, out)
	}

	if _, err = runParityArtifact(t, newPageArtifactCommand, "check", t.TempDir()); err == nil || !strings.Contains(err.Error(), "has no app.json") {
		t.Fatalf("empty folder: %v", err)
	}
}
