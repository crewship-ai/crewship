package orchestrator

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/skills"
	"github.com/crewship-ai/crewship/internal/skills/bundled"
)

func TestArtifactSkillReleaseReachesEveryCLIDiscoveryFile(t *testing.T) {
	body, err := fs.ReadFile(bundled.FS(), "crewship/crewship-artifacts/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		cmd := exec.CommandContext(t.Context(), cfg.Cmd[0], cfg.Cmd[1:]...)
		cmd.Dir, cmd.Stdin = cfg.WorkingDir, cfg.Stdin
		out, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("run skill writer: %w: %s", err, out)
		}
		return covResult("write-skill", string(out)), nil
	}}
	if err := writeAgentSkills(t.Context(), c, "fixture", dir, []SkillBundle{{Slug: "crewship-artifacts", Vendor: "crewship", Content: string(body)}}, covQuietLogger()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		".claude/skills/crewship-artifacts/SKILL.md",
		".agents/skills/crewship-artifacts/SKILL.md",
		".opencode/skills/crewship-artifacts/SKILL.md",
		".factory/skills/crewship-artifacts/SKILL.md",
		".cursor/rules/crewship-artifacts.mdc",
	} {
		t.Run(path, func(t *testing.T) {
			actual, err := os.ReadFile(filepath.Join(dir, path))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(actual, body) {
				t.Fatal("materialized skill differs from the bundled file")
			}
			parsed, err := skills.ParseSKILLMD(string(actual))
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Meta.Version != "1.1.0" {
				t.Errorf("skill version = %q, want 1.1.0", parsed.Meta.Version)
			}
		})
	}
}
