package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

type memoryFallbackRaceOps struct {
	stubDockerOps
	root, target string
}

func (ops memoryFallbackRaceOps) ExecAs(ctx context.Context, _ string, _ string, argv []string) (int, []byte, error) {
	// Model an independent local writer after the UI has read the base.
	lock := memory.NewFileLock(ops.target + ".lock")
	if err := lock.LockContext(ctx); err != nil {
		return 1, nil, err
	}
	err := memory.WriteFileDurable(ops.target, []byte("newer local note\n"), 0o644)
	_ = lock.Unlock()
	if err != nil {
		return 1, nil, err
	}
	if len(argv) != 6 || argv[1] != "--memory-publish-v1" {
		return 3, nil, nil
	}
	err = memory.PublishRootedCAS(ctx, ops.root, filepath.Join(ops.root, argv[3]), argv[4], []byte(argv[5]))
	if errors.Is(err, memory.ErrMemoryConflict) {
		return 5, nil, nil
	}
	return 0, nil, err
}

func TestPeerFallbackPreservesNewerLocalEdit(t *testing.T) {
	f := newMemMutFixture(t)
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	root, err := memory.HostAgentMemoryRoot(f.storage, memMutCrew, memMutSlug)
	if err != nil {
		t.Fatal(err)
	}
	slug := memory.UserSlug("synthetic-user", memMutWS)
	target := memory.PeerPaths{AgentDir: root}.CardPath(slug)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("base note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.SetContainerWriter(memoryFallbackRaceOps{root: root, target: target},
		func(context.Context, string, string) (string, error) { return "fixture", nil })
	c := chatMemoryChat{wsID: memMutWS}
	c.agent.agentID, c.agent.agentSlug, c.agent.crewID = memMutAgent, memMutSlug, memMutCrew
	_, _, err = h.editPeerCardInContainer(t.Context(), c, target, slug, func(current string) (string, bool) {
		return current + "UI note\n", true
	})
	data, readErr := os.ReadFile(target)
	if !errors.Is(err, memory.ErrMemoryConflict) || readErr != nil || string(data) != "newer local note\n" {
		t.Fatalf("concurrent edit not preserved: err=%v read=%v content=%q", err, readErr, data)
	}
}
