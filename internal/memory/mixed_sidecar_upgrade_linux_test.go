package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMixedSidecarUpgradeRecoversNoteWithoutDuplicate(t *testing.T) {
	f := newMutateFixture(t)
	parent := filepath.Join(f.dir, "agent")
	if err := os.Mkdir(parent, 0755); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(parent, "AGENT.md")
	denyHostWrites(t, parent)

	unsupported := errors.New("container memory write unavailable (exit 2)")
	upgraded := false
	note := f.req("mixed-create", OpReplace, "new note\n")
	note.StorageRoot = f.dir
	note.DeniedWrite = func(ctx context.Context, expected string, content []byte) error {
		if !upgraded {
			return unsupported
		}
		if err := os.Chmod(parent, 0755); err != nil {
			return err
		}
		defer func() { _ = os.Chmod(parent, 0555) }()
		return PublishRootedCAS(ctx, f.dir, f.path, expected, content)
	}
	if _, err := MutateRooted(t.Context(), f.db, note); !errors.Is(err, unsupported) {
		t.Fatalf("old sidecar error: %v", err)
	}
	if _, err := os.Stat(f.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old sidecar unexpectedly created the note: %v", err)
	}
	upgraded = true
	if _, err := MutateRooted(t.Context(), f.db, note); err != nil {
		t.Fatalf("new sidecar could not retry the create: %v", err)
	}
	again, err := MutateRooted(t.Context(), f.db, note)
	if err != nil || !again.Idempotent {
		t.Fatalf("repeat was not idempotent: result=%+v error=%v", again, err)
	}
	if got, err := os.ReadFile(f.path); err != nil || string(got) != "new note\n" {
		t.Fatalf("retried note = %q, err=%v", got, err)
	}
}
