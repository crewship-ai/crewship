//go:build unix

package api

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestMutationContainerScriptReplacesAtomically(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("sh is required: %v", err)
	}
	root := t.TempDir()
	run := func(rel, body string) int {
		cmd := exec.Command(sh, "-c", mutationContainerScript, "crewship-memory-mutate", root, rel, body)
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			t.Fatal(err)
		}
		return 0
	}
	if code := run("AGENT.md", "first\n"); code != 0 {
		t.Fatalf("create exit %d", code)
	}
	if code := run("AGENT.md", "second\n"); code != 0 {
		t.Fatalf("replace exit %d", code)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "AGENT.md")); string(got) != "second\n" {
		t.Fatalf("AGENT.md = %q", got)
	}
	if code := run("daily/2026-11-30.md", "log\n"); code != 0 {
		t.Fatalf("daily exit %d", code)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "daily", "2026-11-30.md")); string(got) != "log\n" {
		t.Fatalf("daily = %q", got)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".md" && e.Name() != "daily" {
			t.Errorf("leftover %s", e.Name())
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "x.md"), filepath.Join(root, "pins.md")); err != nil {
		t.Fatal(err)
	}
	if code := run("pins.md", "evil\n"); code != 3 {
		t.Fatalf("symlinked document exit %d, want 3", code)
	}
	if _, err := os.Stat(filepath.Join(outside, "x.md")); !os.IsNotExist(err) {
		t.Fatal("wrote through a symlink")
	}
}

func TestMemoryMutationDeniedWriteExecsInTheCrewContainer(t *testing.T) {
	ops := &recordingInitOps{}
	h := &MemoryMutationHandler{}
	h.SetContainerWriter(ops, func(context.Context, string, string) (string, error) { return "crew-container", nil })
	if err := execMutationDocument(context.Background(), h, "crew-container", containerMemoryDest("alex"), "daily/2026-11-30.md", []byte("log\n")); err != nil {
		t.Fatal(err)
	}
	if len(ops.calls) != 1 || ops.users[0] != mutationContainerUser {
		t.Fatalf("calls %q users %q", ops.calls, ops.users)
	}
	cmd := ops.calls[0]
	if len(cmd) != 7 || cmd[4] != "/crew/agents/alex/.memory" || cmd[5] != "daily/2026-11-30.md" || cmd[6] != "log\n" {
		t.Fatalf("cmd = %q", cmd)
	}
	for _, bad := range []string{"", "/etc/passwd", "../x.md", "a/../../b"} {
		if err := execMutationDocument(context.Background(), h, "c", "/crew/shared/.memory", bad, []byte("x")); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := execMutationDocument(context.Background(), h, "c", "/crew/shared/.memory", "AGENT.md", []byte("a\x00b")); err == nil {
		t.Error("accepted NUL")
	}
	if h2 := (&MemoryMutationHandler{}); h2.deniedWrite(memoryMutationTarget{}) != nil {
		t.Error("deniedWrite without a container writer")
	}
}
