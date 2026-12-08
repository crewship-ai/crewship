package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The crew diff never carries a chat attachment: every attachments/ folder,
// at any depth and in any letter case, is left out of the whole repository's
// diff, and the rest of the work still shows, also from a subfolder.
func TestGitDiffScriptLeavesOutAttachments(t *testing.T) {
	// Every build and CI image has git; its absence is a failure, not a skip.
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("git not installed:", err)
	}
	repo := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "base")
	git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	for name, body := range map[string]string{
		"alex/attachments/chat-a/offer.txt": "SECRET-A",
		"alex/Attachments/chat-b/plan.txt":  "SECRET-B",
		"ATTACHMENTS/chat-c/x.txt":          "SECRET-C",
		"alex/src/work.txt":                 "visible work",
	} {
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(repo, "add", "-A")
	git(repo, "commit", "-q", "-m", "work")
	// Uncommitted change to an attachment and to work, for the no-base branch.
	_ = os.WriteFile(filepath.Join(repo, "alex/attachments/chat-a/offer.txt"), []byte("SECRET-A2"), 0o644)

	for _, dir := range []string{repo, filepath.Join(repo, "alex")} {
		cmd := exec.Command("sh", "-c", gitDiffScript)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CRW_NONCE=N0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("script: %v %s", err, out)
		}
		s := string(out)
		if strings.Contains(s, "SECRET") || strings.Contains(strings.ToLower(s), "attachments/") {
			t.Fatalf("diff from %s shows an attachment:\n%s", dir, s)
		}
		if !strings.Contains(s, "alex/src/work.txt") || !strings.Contains(s, "visible work") {
			t.Fatalf("diff from %s lost the work:\n%s", dir, s)
		}
	}
}
