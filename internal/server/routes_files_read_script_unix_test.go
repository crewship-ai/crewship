//go:build unix

package server

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/api"
)

// The container replay runs this script as the agent user, so it must refuse a
// protected file reached through a symbolic or hard link the same way the
// host read does.
func TestCrewFileReadScriptRefusesProtectedFilesThroughLinks(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("sh is required: %v", err)
	}
	fence := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fence, "riley", ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		if err := os.WriteFile(filepath.Join(fence, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("riley/.codex/auth.json", "PLACEHOLDER")
	write("riley/report.md", "report")
	if err := os.Symlink(".codex/auth.json", filepath.Join(fence, "riley", "alias.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("report.md", filepath.Join(fence, "riley", "latest.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(fence, "riley", ".codex", "auth.json"), filepath.Join(fence, "riley", "hard.txt")); err != nil {
		t.Fatal(err)
	}
	// Another agent's directory reaching riley's login through a link.
	if err := os.MkdirAll(filepath.Join(fence, "sam"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../riley/.codex/auth.json", filepath.Join(fence, "sam", "copy.txt")); err != nil {
		t.Fatal(err)
	}
	protected := strings.Join(api.ProtectedAgentConfigRelPaths(), "\n")

	run := func(src string) (string, int) {
		cmd := exec.Command(sh, "-c", crewFileReadScript)
		cmd.Env = append(os.Environ(), "SRC="+filepath.Join(fence, src), "FENCE="+fence, "PROTECTED="+protected)
		out, err := cmd.Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return string(out), exit.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}
	if out, code := run("riley/alias.txt"); code != 5 || out != "" {
		t.Fatalf("link to a protected file: exit %d, output %q; want exit 5 and no bytes", code, out)
	}
	if out, code := run("riley/.codex/auth.json"); code != 5 || out != "" {
		t.Fatalf("protected file: exit %d, output %q; want exit 5", code, out)
	}
	if out, code := run("riley/hard.txt"); code != 5 || out != "" {
		t.Fatalf("hard link to a protected file: exit %d, output %q; want exit 5", code, out)
	}
	if out, code := run("sam/copy.txt"); code != 5 || out != "" {
		t.Fatalf("link from another agent: exit %d, output %q; want exit 5", code, out)
	}
	if out, code := run("riley/latest.md"); code != 0 || out != "report" {
		t.Fatalf("ordinary link: exit %d, output %q; want the file", code, out)
	}
}
