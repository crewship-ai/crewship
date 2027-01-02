package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

type quietPreparer struct{ err error }

// Prepare takes as long as a backup needs to open and close its window.
func (p *quietPreparer) Prepare(ctx context.Context) error {
	w, err := quiesce.Default().Begin(ctx, quiesce.Options{HoldCap: time.Minute, BusyWait: time.Second, DrainTimeout: 5 * time.Second})
	if err != nil {
		p.err = err
		return nil
	}
	w.Release()
	return craftengine.ErrNotCompiled
}

// An instance backup does not wait for an engine that is being compiled.
func TestPreparingAnEngineDoesNotHoldUpABackup(t *testing.T) {
	var p quietPreparer
	failed := errors.New("not called")
	err := quiesce.Do(t.Context(), func(ctx context.Context) error {
		failed = nil
		return prepareEngine(ctx, &p, time.Minute, &failed)
	})
	if err != nil || failed != nil || p.err != nil {
		t.Fatalf("%v, %v, %v", err, failed, p.err)
	}
}
