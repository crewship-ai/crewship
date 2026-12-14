//go:build !linux

package backup

import (
	"context"
	"fmt"
	"runtime"

	"github.com/crewship-ai/crewship/internal/writerlease"
)

type forceStage struct {
	dir, previous string
	skipped       []string
}

// errForceNeedsLinux names the operating system: the staged, atomically
// switched replacement --force performs exists on Linux only. It still
// matches writerlease.ErrUnsupportedStorage.
func errForceNeedsLinux() error {
	return fmt.Errorf("--force needs Linux (this is %s); recover into an empty --data-dir and swap the directories yourself: %w", runtime.GOOS, writerlease.ErrUnsupportedStorage)
}

func beginForceStage(context.Context, string) (*forceStage, error) {
	return nil, errForceNeedsLinux()
}
func (*forceStage) commit(context.Context) (bool, error) {
	return false, errForceNeedsLinux()
}
func (*forceStage) close() {}
