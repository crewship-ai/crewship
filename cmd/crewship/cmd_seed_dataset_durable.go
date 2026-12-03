package main

import (
	"context"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/memory"
)

// reserveDatasetFile durably creates path only when it does not exist yet and
// returns os.ErrExist when another run already holds it. The seed keeps its
// one-shot reservations (a paid chat turn, a review run, an external channel)
// in such files, so a crash must never leave a torn or half-written marker.
func reserveDatasetFile(path string, content []byte) error {
	created, err := memory.InitializeFile(context.Background(), filepath.Dir(path), path, content)
	if err != nil {
		return err
	}
	if !created {
		return os.ErrExist
	}
	// InitializeFile publishes 0664 files; these reservations are private.
	return os.Chmod(path, 0o600)
}
