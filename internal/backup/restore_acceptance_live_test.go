//go:build livedocker

package backup

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
)

func TestLive_RestoreOrdinaryFilesAndMissingMemory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cli := newLiveClient(t)
	lc := startLiveCrew(ctx, t, cli, fmt.Sprintf("acceptance-2777-%d", time.Now().UnixNano()), true)
	ops := &MobyDockerOps{Client: cli}
	crew := CrewTarget{ID: "acceptance", Slug: "acceptance", ContainerID: lc.id}
	lc.mustSh(ctx, t, "1001:1001", `printf ordinary > /crew/shared/ordinary.txt; printf workspace > /workspace/probe.txt`)
	plain, _ := collectToPayload(ctx, t, ops, crew, ScopeLevelStandard, true)
	lc.mustSh(ctx, t, "1001:1001", `rm /crew/shared/ordinary.txt /workspace/probe.txt`)
	if err := RestoreCrew(ctx, ops, lc.id, crew.Slug, plain); err != nil {
		t.Fatalf("ordinary files without memory: %v", err)
	}
	if got := lc.stat(ctx, t, "/crew/shared/ordinary.txt"); got.content != "ordinary" {
		t.Fatalf("ordinary file: %+v", got)
	}
	lc.mustSh(ctx, t, "1001:1001", `mkdir -p /crew/shared/.memory/nested; printf memory > /crew/shared/.memory/nested/fact.txt`)
	withMemory, _ := collectToPayload(ctx, t, ops, crew, ScopeLevelStandard)
	lc.mustSh(ctx, t, "1001:1001", `rm -rf /crew/shared/.memory`)
	if err := RestoreCrew(ctx, ops, lc.id, crew.Slug, withMemory); err != nil {
		t.Fatalf("missing memory directories: %v", err)
	}
	if got := lc.stat(ctx, t, "/crew/shared/.memory/nested/fact.txt"); got.content != "memory" {
		t.Fatalf("memory file: %+v", got)
	}
	// A second restore must also succeed into the now sidecar-owned files.
	if err := RestoreCrew(ctx, ops, lc.id, crew.Slug, withMemory); err != nil {
		t.Fatalf("repeat restore: %v", err)
	}
}

// The agent (1001) and the memory writer (1002) go on writing in memory folders
// a restore made, as they do in those the server made.
func TestLive_RestoredMemoryIsSharedByAgentAndWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cli := newLiveClient(t)
	lc := startLiveCrew(ctx, t, cli, fmt.Sprintf("memory-%d", time.Now().UnixNano()), true)
	ops := &MobyDockerOps{Client: cli}
	crew := CrewTarget{ID: "memory", Slug: "memory", ContainerID: lc.id}
	const gone, stays = "/crew/agents/robin/.memory/daily", "/crew/agents/lark/.memory/daily"
	// The folders as the server makes them, then a note the agent wrote with the
	// usual umask: a restore gives it to 1002, so it needs the group's write.
	lc.mustSh(ctx, t, "1001:1001", "umask 002; mkdir -p /crew/agents/robin/.memory /crew/agents/lark/.memory; "+memory.MemoryOwnershipCmd("/crew")+"; mkdir "+gone+" "+stays+"; umask 022; echo remember > "+gone+"/note.md; echo remember > "+stays+"/note.md; chmod g+w "+stays+"/note.md")
	payload, _ := collectToPayload(ctx, t, ops, crew, ScopeLevelStandard)
	lc.mustSh(ctx, t, "1001:1001", "rm -rf /crew/agents/robin/.memory")
	plan, err := planCrewFiles(ctx, ops, lc.id, crew.Slug, crew.Slug, payload, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.add(ctx); err != nil {
		t.Fatal(err)
	}
	if plan.files.Memory != 1 {
		t.Errorf("counted %+v", plan.files)
	}
	for _, dir := range []string{gone, stays} {
		for _, d := range []string{dir, strings.TrimSuffix(dir, "/daily")} {
			if got := lc.stat(ctx, t, d); got.mode != "2775" || got.gid != "1002" {
				t.Errorf("%s: %+v", d, got)
			}
		}
		say := func(user, want, script string) {
			t.Helper()
			if out, code := lc.sh(ctx, t, user, "umask 022; cd "+dir+" && "+script); code != 0 || strings.TrimSpace(out) != want {
				t.Errorf("%s as %s: exit %d, %q, want %q", dir, user, code, out, want)
			}
		}
		say("1001:1001", "remember", "cat note.md && echo changed > note.md")
		say("1002:1002", "changed", "cat note.md && echo again > note.md")
		say("1001:1001", "", "echo agent > from-agent.md")
		// The writer replaces a file and opens it to the group (memory.WriteFile).
		say("1002:1002", "agent", "cat from-agent.md && echo writer > w && chmod g+w w && mv w from-agent.md && echo writer > w && chmod g+w w && mv w from-writer.md")
		say("1001:1001", "writer\nwriter", "cat from-agent.md from-writer.md && echo agent > from-writer.md && echo agent > from-agent.md")
		say("1002:1002", "agent\nagent", "cat from-agent.md from-writer.md")
		for _, name := range []string{"/note.md", "/from-agent.md", "/from-writer.md"} {
			if got := lc.stat(ctx, t, dir+name); got.gid != "1002" {
				t.Errorf("%s%s: %+v", dir, name, got)
			}
		}
	}
}
