package orchestrator

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	dir := materializeFixtureSkill(t, SkillBundle{Slug: "crewship-artifacts", Vendor: "crewship", Content: string(body)})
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
			if parsed.Meta.Version != "1.2.0" {
				t.Errorf("skill version = %q, want 1.2.0", parsed.Meta.Version)
			}
		})
	}
}

func materializeFixtureSkill(t *testing.T, bundle SkillBundle) string {
	t.Helper()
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
	if err := writeAgentSkills(t.Context(), c, "fixture", dir, []SkillBundle{bundle}, covQuietLogger()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A controlled stand-in for a CLI agent selects a named skill and follows
// its single fixed instruction. Never execute arbitrary skill text.
func TestPostUpdateSkillInvocation(t *testing.T) {
	const slug = "uppercase-label"
	const body = `---
name: uppercase-label
description: Convert an ASCII label to uppercase.
runtime: SCRIPT
---
tr a-z A-Z
`
	dir := materializeFixtureSkill(t, SkillBundle{Slug: slug, Vendor: "fixture", Content: body})
	raw, err := os.ReadFile(filepath.Join(dir, ".agents", "skills", slug, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill, err := skills.ParseSKILLMD(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if skill.Meta.Name != slug || skill.Meta.Runtime != "SCRIPT" || strings.TrimSpace(skill.Content) != "tr a-z A-Z" {
		t.Fatal("unexpected skill or instruction")
	}
	args := strings.Fields(skill.Content)
	for _, label := range []string{"release-42", "build-17"} {
		cmd := exec.CommandContext(t.Context(), "tr", args[1:]...)
		cmd.Dir = dir
		cmd.Env = []string{"LC_ALL=C"}
		cmd.Stdin = strings.NewReader(label)
		output, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(output) != strings.ToUpper(label) {
			t.Fatalf("incorrect skill output %q", output)
		}
	}
}
