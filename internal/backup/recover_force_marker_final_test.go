//go:build linux

package backup_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A recover that stopped after the database landed leaves the
// recovery-incomplete marker, and the operator is told to pass --force. The
// forced recover that then succeeds must not publish that old marker, or
// `crewship start` refuses a finished recovery.
func TestRecoverForceClearsMarkerOfEarlierFailedRecover(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	created := f.create(t, true)
	target := filepath.Join(t.TempDir(), "data")
	opts := backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: target}

	undo := backup.SetAfterRecoveryHeldForTest(func() error { return errors.New("injected failure after the database landed") })
	_, err := backup.RecoverInstance(ctx, opts)
	undo()
	if err == nil {
		t.Fatal("the injected failure did not fail the first recover")
	}
	if err := backup.CheckRecoveryIncomplete(target); !errors.Is(err, backup.ErrRecoveryIncomplete) {
		t.Fatalf("after the failed recover CheckRecoveryIncomplete = %v, want ErrRecoveryIncomplete", err)
	}

	opts.Force = true
	rep, err := backup.RecoverInstance(ctx, opts)
	if err != nil {
		t.Fatalf("forced recover: %v", err)
	}
	if rep.Result == backup.RestoreResultFailed {
		t.Fatalf("forced recover result = %s", rep.Result)
	}
	if err := backup.CheckRecoveryIncomplete(target); err != nil {
		t.Fatalf("a successful forced recover kept the earlier marker: %v", err)
	}
}
