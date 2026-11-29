package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

func TestWriteAgentSkills_CursorPreservesUserRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	interruptUpgrade := false
	interrupted := 0
	container := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		cmd := exec.CommandContext(ctx, cfg.Cmd[0], cfg.Cmd[1:]...)
		cmd.Dir, cmd.Stdin = cfg.WorkingDir, cfg.Stdin
		if interruptUpgrade && strings.HasPrefix(covScript(cfg), "rule=") {
			// Fail after the new .mdc is in place and before the snapshot
			// can be finalized. The next exec sees the interrupted state.
			cmd.Stdin = strings.NewReader(`mv() {
				case "$3" in
					'.cursor/.crewship-skill-rules/.pending/'*) ;;
					'.cursor/.crewship-skill-rules/'*) return 1 ;;
				esac
				command mv "$@"
			}
			` + covScript(cfg))
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			if interruptUpgrade {
				interrupted++
				return nil, err
			}
			t.Errorf("skill command failed: %v: %s", err, out)
			return nil, err
		}
		return &provider.ExecResult{Reader: io.NopCloser(bytes.NewReader(out))}, nil
	}}
	write := func(rel, contents string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(rel, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, rel))
		if want == "" && os.IsNotExist(err) {
			return
		}
		if err != nil || string(got) != want || want == "" {
			t.Errorf("%s contains %q, want %q (empty means absent): %v", rel, got, want, err)
		}
	}
	const oldBody = "Legacy installed skill.\n"
	write(".claude/skills/legacy/SKILL.md", oldBody)
	write(".agents/skills/legacy/SKILL.md", oldBody)
	write(".cursor/rules/legacy.mdc", oldBody)
	write(".claude/skills/custom/SKILL.md", oldBody)
	write(".cursor/rules/custom.mdc", "Custom instructions.\n")
	write(".cursor/rules/unknown.mdc", "Unknown origin.\n")
	write(".cursor/rules/conflict.mdc", "Existing rule under the new slug.\n")

	craft := SkillBundle{Slug: "crewship-craft", Content: "New installed skill.\n"}
	edited := SkillBundle{Slug: "edited", Content: "Managed initially.\n"}
	conflict := SkillBundle{Slug: "conflict", Content: "Assigned skill.\n"}
	if err := writeAgentSkills(ctx, container, "cid", dir, []SkillBundle{craft, edited, conflict}, nil); err != nil {
		t.Fatal(err)
	}
	check(".cursor/rules/legacy.mdc", "")
	check(".cursor/rules/crewship-craft.mdc", craft.Content)
	check(".cursor/.crewship-skill-rules/crewship-craft", craft.Content)
	check(".cursor/rules/edited.mdc", edited.Content)
	check(".cursor/rules/conflict.mdc", "Existing rule under the new slug.\n")

	oldCraft, oldEdited := craft.Content, edited.Content
	craft.Content, edited.Content = "Interrupted upgrade.\n", "Also interrupted.\n"
	interruptUpgrade = true
	if err := writeAgentSkills(ctx, container, "cid", dir, []SkillBundle{craft, edited}, nil); err != nil {
		t.Fatal(err)
	}
	interruptUpgrade = false
	if interrupted != 2 {
		t.Fatalf("expected 2 interrupted updates, got %d", interrupted)
	}
	check(".cursor/rules/crewship-craft.mdc", craft.Content)
	check(".cursor/.crewship-skill-rules/crewship-craft", oldCraft)
	check(".cursor/.crewship-skill-rules/.pending/crewship-craft", craft.Content)
	check(".cursor/.crewship-skill-rules/edited", oldEdited)
	write(".cursor/rules/edited.mdc", "Edited by the user.\n")

	craft.Content = "Latest installed skill.\n"
	if err := writeAgentSkills(ctx, container, "cid", dir, []SkillBundle{craft, edited}, nil); err != nil {
		t.Fatal(err)
	}
	check(".cursor/rules/crewship-craft.mdc", craft.Content)
	check(".cursor/.crewship-skill-rules/crewship-craft", craft.Content)
	check(".cursor/.crewship-skill-rules/.pending/crewship-craft", "")
	check(".cursor/rules/edited.mdc", "Edited by the user.\n")

	// Unassign directly from an interrupted upgrade as well.
	craft.Content = "Interrupted again.\n"
	interruptUpgrade = true
	if err := writeAgentSkills(ctx, container, "cid", dir, []SkillBundle{craft, edited}, nil); err != nil {
		t.Fatal(err)
	}
	interruptUpgrade = false
	check(".cursor/.crewship-skill-rules/.pending/crewship-craft", craft.Content)
	if err := writeAgentSkills(ctx, container, "cid", dir, nil, nil); err != nil {
		t.Fatal(err)
	}
	check(".cursor/rules/crewship-craft.mdc", "")
	check(".cursor/.crewship-skill-rules/crewship-craft", "")
	check(".cursor/.crewship-skill-rules/.pending/crewship-craft", "")
	check(".cursor/rules/edited.mdc", "Edited by the user.\n")
	check(".cursor/.crewship-skill-rules/.pending/edited", "")
	check(".cursor/rules/custom.mdc", "Custom instructions.\n")
	check(".cursor/rules/unknown.mdc", "Unknown origin.\n")
	check(".cursor/rules/conflict.mdc", "Existing rule under the new slug.\n")
}

// fakeContainer captures every writeFileViaContainer call as a virtual
// filesystem so the test can assert which files landed. The skills
// writer only ever calls Exec to issue a base64-decoded write, so we
// parse that command back into the (path) it targeted.
type fakeContainer struct {
	mu     sync.Mutex
	writes map[string]string
	failOn map[string]bool
}

func newFakeContainer() *fakeContainer {
	return &fakeContainer{writes: map[string]string{}, failOn: map[string]bool{}}
}

func (f *fakeContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if len(cfg.Cmd) < 3 && cfg.Stdin == nil {
		return nil, errors.New("unexpected cmd")
	}
	script := covScript(cfg)
	var relPath string
	if line, _, ok := strings.Cut(script, "\n"); ok && strings.HasPrefix(line, "rule='") {
		relPath = strings.TrimSuffix(strings.TrimPrefix(line, "rule='"), "'")
	} else {
		_, rest, ok := strings.Cut(script, "> ")
		if !ok {
			return nil, errors.New("script missing redirect")
		}
		relPath, _, _ = strings.Cut(rest, " ")
		relPath = strings.Trim(relPath, "'\"")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOn[relPath] {
		return nil, errors.New("simulated failure on " + relPath)
	}
	f.writes[relPath] = "<written>"
	return &provider.ExecResult{Reader: io.NopCloser(strings.NewReader(""))}, nil
}

// Stub out the rest of provider.ContainerProvider — only Exec is
// invoked by the skills writer; everything else can be a no-op.
func (f *fakeContainer) EnsureCrewRuntime(_ context.Context, _ provider.CrewConfig) (string, error) {
	return "", nil
}
func (f *fakeContainer) StopCrewRuntime(_ context.Context, _ string) error   { return nil }
func (f *fakeContainer) RemoveCrewRuntime(_ context.Context, _ string) error { return nil }
func (f *fakeContainer) ContainerStatus(_ context.Context, _ string) (*provider.ContainerStatus, error) {
	return nil, nil
}
func (f *fakeContainer) ContainerStats(_ context.Context, _ string) (*provider.ContainerMetrics, error) {
	return nil, nil
}

// A finished exec, which is what a working container reports once its command
// has run. Returning (running=true, 0) modelled the ambiguity this package now
// refuses to read — "still going" and "exited cleanly" cannot be the same
// answer, and callers wait for the process to actually exit (#1779).
func (f *fakeContainer) ExecInspect(_ context.Context, _ string) (bool, int, error) {
	return false, 0, nil
}
func (f *fakeContainer) CrewContainerName(_ string, slug string) string { return "test-" + slug }
func (f *fakeContainer) CopyToContainer(_ context.Context, _ string, _ string, _ io.Reader) error {
	return nil
}

func TestWriteAgentSkills_NoOpWhenEmpty(t *testing.T) {
	t.Parallel()
	fc := newFakeContainer()
	if err := writeAgentSkills(context.Background(), fc, "cid", "/work", nil, nil); err != nil {
		t.Fatalf("expected nil for empty input, got %v", err)
	}
	if len(fc.writes) != 0 {
		t.Errorf("expected no writes, got %d", len(fc.writes))
	}
}

func TestWriteAgentSkills_MaterialisesAllFiveTargets(t *testing.T) {
	t.Parallel()
	fc := newFakeContainer()
	skills := []SkillBundle{{
		Slug:    "pdf-extract",
		Vendor:  "anthropic",
		Content: "---\nname: pdf-extract\n---\n# Body",
	}}
	if err := writeAgentSkills(context.Background(), fc, "cid", "/work", skills, nil); err != nil {
		t.Fatalf("write: %v", err)
	}
	wantPaths := []string{
		".claude/skills/pdf-extract/SKILL.md",
		".agents/skills/pdf-extract/SKILL.md",
		".opencode/skills/pdf-extract/SKILL.md",
		".factory/skills/pdf-extract/SKILL.md",
		".cursor/rules/pdf-extract.mdc",
	}
	for _, p := range wantPaths {
		if _, ok := fc.writes[p]; !ok {
			t.Errorf("expected write at %q, did not happen. writes: %v", p, fc.writes)
		}
	}
}

func TestWriteAgentSkills_SkipsBundlesWithEmptySlugOrContent(t *testing.T) {
	t.Parallel()
	fc := newFakeContainer()
	skills := []SkillBundle{
		{Slug: "", Content: "x"},
		{Slug: "y", Content: ""},
		{Slug: "good", Content: "ok"},
	}
	if err := writeAgentSkills(context.Background(), fc, "cid", "/work", skills, nil); err != nil {
		t.Fatalf("write: %v", err)
	}
	for path := range fc.writes {
		if !strings.Contains(path, "good") {
			t.Errorf("unexpected write at %q — only 'good' should land", path)
		}
	}
}

func TestWriteAgentSkills_PartialFailureIsNonFatal(t *testing.T) {
	t.Parallel()
	fc := newFakeContainer()
	fc.failOn[".cursor/rules/sk.mdc"] = true
	skills := []SkillBundle{{Slug: "sk", Content: "ok"}}
	if err := writeAgentSkills(context.Background(), fc, "cid", "/work", skills, nil); err != nil {
		t.Fatalf("partial failure should not be fatal: %v", err)
	}
	if len(fc.writes) != 4 {
		t.Errorf("expected 4 successful writes, got %d (%v)", len(fc.writes), fc.writes)
	}
}

func TestWriteAgentSkills_ReturnsErrorWhenAllPathsFail(t *testing.T) {
	t.Parallel()
	fc := newFakeContainer()
	fc.failOn[".claude/skills/sk/SKILL.md"] = true
	fc.failOn[".agents/skills/sk/SKILL.md"] = true
	fc.failOn[".opencode/skills/sk/SKILL.md"] = true
	fc.failOn[".factory/skills/sk/SKILL.md"] = true
	fc.failOn[".cursor/rules/sk.mdc"] = true
	skills := []SkillBundle{{Slug: "sk", Content: "ok"}}
	err := writeAgentSkills(context.Background(), fc, "cid", "/work", skills, nil)
	if err == nil {
		t.Fatal("expected error when every path fails")
	}
}
