//go:build !linux

package backup

import (
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/writerlease"
)

func TestForceRecoveryUnsupportedNamesOS(t *testing.T) {
	_, err := beginForceStage(t.Context(), t.TempDir())
	if !errors.Is(err, writerlease.ErrUnsupportedStorage) {
		t.Fatalf("err = %v, want it to match ErrUnsupportedStorage", err)
	}
	for _, want := range []string{"--force needs Linux", runtime.GOOS, "empty --data-dir"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not say %q", err, want)
		}
	}
}
