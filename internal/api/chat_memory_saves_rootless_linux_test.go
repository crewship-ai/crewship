package api

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
)

type peerCardFallbackOps struct {
	stubDockerOps
	cardPath string
	entered  chan struct{}
	release  chan struct{}
}

func (ops peerCardFallbackOps) ExecAs(ctx context.Context, _ string, _ string, cmd []string) (int, []byte, error) {
	ops.entered <- struct{}{}
	select {
	case <-ops.release:
	case <-ctx.Done():
		return 1, nil, ctx.Err()
	}
	return 0, nil, os.WriteFile(ops.cardPath, []byte(cmd[6]), 0o644)
}

func TestChatMemorySave_ConcurrentRootlessPeerEdits(t *testing.T) {
	f := newMemMutFixture(t)
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	root, err := memory.HostAgentMemoryRoot(f.storage, memMutCrew, memMutSlug)
	if err != nil {
		t.Fatal(err)
	}
	userID := "test-user-id"
	card := memory.PeerPaths{AgentDir: root}.CardPath(memory.UserSlug(userID, memMutWS))
	if err := os.MkdirAll(filepath.Dir(card), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(card+".lock", nil, 0o444); err != nil {
		t.Fatal(err)
	}
	editHost := memory.EditPeerCard
	probe, err := os.OpenFile(card+".lock", os.O_RDWR, 0)
	switch {
	case err == nil:
		probe.Close()
		// A privileged test process can open the real sentinel. Model the
		// same denial at the host edit boundary so both concurrent calls
		// still exercise the container writer and its production lock.
		editHost = func(context.Context, memory.PeerPaths, string, string, func(string) (string, error)) (string, error) {
			return "", &fs.PathError{Op: "open", Path: card + ".lock", Err: syscall.EACCES}
		}
	case !errors.Is(err, fs.ErrPermission):
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ops := peerCardFallbackOps{cardPath: card, entered: make(chan struct{}, 2), release: make(chan struct{})}
	h.SetContainerWriter(ops, func(context.Context, string, string) (string, error) { return "crew", nil })
	c := chatMemoryChat{wsID: memMutWS, userID: userID}
	c.agent.agentID, c.agent.agentSlug, c.agent.crewID = memMutAgent, memMutSlug, memMutCrew
	results := make(chan *chatMemoryFailure, 2)
	edit := func(line string) {
		_, failure := h.editOwnPeerCard(ctx, c, func(current string) (string, bool) {
			next, added := memory.AddPeerEntries(current, []string{line})
			return next, added[0]
		}, editHost)
		results <- failure
	}
	go edit("First note.")
	select {
	case <-ops.entered:
	case <-ctx.Done():
		t.Fatal("first edit did not reach the container writer")
	}
	second := make(chan struct{})
	go func() {
		close(second)
		edit("Second note.")
	}()
	<-second
	select {
	case <-ops.entered:
		t.Error("second edit reached the container before the first finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(ops.release)
	for range 2 {
		if failure := <-results; failure != nil {
			t.Fatalf("edit failed: %+v", failure)
		}
	}
	content := f.peerCard(userID)
	if !strings.Contains(content, "First note.") || !strings.Contains(content, "Second note.") {
		t.Fatalf("lost an edit: %q", content)
	}
}
