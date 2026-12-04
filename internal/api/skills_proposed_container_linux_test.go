package api

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

func TestSkillContainerStagesWithoutLinkUtility(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"cat", "chmod", "ln", "mktemp", "rm", "rmdir", "wc"} {
		source, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(source, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	ops := &localSkillShellOps{root: root, path: bin}
	const rel = "crew/topics/.proposed"
	occupied := filepath.Join(root, rel, "skill-proposal.md")
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	name, err := execStageSkill(t.Context(), ops, "c", memory.ContainerCrewMemoryRoot, rel, "proposal", "document")
	if err != nil || name != "skill-proposal-2.md" {
		t.Fatalf("stage with ln -T: %q, %v", name, err)
	}
	entries, err := os.ReadDir(occupied)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the existing directory received an entry: %v, %v", entries, err)
	}
}
