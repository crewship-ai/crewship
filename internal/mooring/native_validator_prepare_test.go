package mooring

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// preparedEngine is a Word engine whose one-time setup takes prepare and whose
// run either echoes the candidate (a sound document) or waits for its deadline.
type preparedEngine struct {
	prepare  time.Duration
	hang     bool
	prepared atomic.Int32
}

func (e *preparedEngine) Application() string { return "wordcraft" }
func (e *preparedEngine) Runtime() string     { return "test" }
func (e *preparedEngine) SHA256() string      { return "" }
func (e *preparedEngine) Root(dir string) string {
	return dir
}

func (e *preparedEngine) Prepare(context.Context) error {
	time.Sleep(e.prepare)
	e.prepared.Add(1)
	return nil
}

func (e *preparedEngine) Run(ctx context.Context, dir string, args []string, _ io.Writer, stderr io.Writer) error {
	if e.prepared.Load() == 0 {
		return errors.New("run before prepare")
	}
	if e.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	raw, err := os.ReadFile(filepath.Join(dir, "candidate.json"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "validated.json"), raw, 0o600); err != nil {
		return err
	}
	_, err = io.WriteString(stderr, "wrote "+args[2]+"\n")
	return err
}

// An engine still being prepared is not a verdict on the document: the
// validation answers ErrEnginePreparing, never ErrNativeValidation, and the
// same preparation then lets it through.
func TestNativeCLIValidatorAnswersPreparingWhileTheEngineCompiles(t *testing.T) {
	wait := EnginePrepareWait
	EnginePrepareWait = 30 * time.Millisecond
	t.Cleanup(func() { EnginePrepareWait = wait })
	engine := &preparedEngine{prepare: 300 * time.Millisecond}
	v := NativeCLIValidator{Application: "wordcraft", Engine: engine, Timeout: time.Second}
	err := v.Validate(t.Context(), []byte(`{"body":[]}`))
	var preparing *EnginePreparingError
	if !errors.Is(err, ErrEnginePreparing) || errors.Is(err, ErrNativeValidation) || !errors.As(err, &preparing) || preparing.Application != "wordcraft" {
		t.Fatalf("err = %v, want the engine named as preparing", err)
	}
	EnginePrepareWait = 5 * time.Second
	if err := v.Validate(t.Context(), []byte(`{"body":[]}`)); err != nil {
		t.Fatal(err)
	}
	if engine.prepared.Load() != 1 {
		t.Fatalf("prepared %d times", engine.prepared.Load())
	}
}

// The engine's one-time compile is not charged to the document: the first
// validation after a start or an installation failed a sound document as
// "invalid native document" when a loaded host stretched that compile past the
// 30 s deadline (Craft packages browser gate, Word package, 21 December 2026).
func TestNativeCLIValidatorPreparesTheEngineBeforeItsDeadline(t *testing.T) {
	engine := &preparedEngine{prepare: 200 * time.Millisecond}
	v := NativeCLIValidator{Application: "wordcraft", Engine: engine, Timeout: 100 * time.Millisecond}
	if err := v.Validate(t.Context(), []byte(`{"body":[]}`)); err != nil {
		t.Fatalf("a sound document failed because the engine compiled slowly: %v", err)
	}
}

// A run that misses its deadline is still a failed validation, and says so.
func TestNativeCLIValidatorNamesAMissedDeadline(t *testing.T) {
	engine := &preparedEngine{hang: true}
	v := NativeCLIValidator{Application: "wordcraft", Engine: engine, Timeout: 50 * time.Millisecond}
	err := v.Validate(t.Context(), []byte(`{"body":[]}`))
	if !errors.Is(err, ErrNativeValidation) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a validation failure naming the deadline", err)
	}
}

// Word import and export wait for the same preparation and say the engine is
// being prepared instead of failing the file as unreadable.
func TestWordImportAndExportWaitForTheEngine(t *testing.T) {
	wait := EnginePrepareWait
	EnginePrepareWait = 20 * time.Millisecond
	t.Cleanup(func() { EnginePrepareWait = wait })
	engine := &preparedEngine{prepare: 300 * time.Millisecond}
	if _, err := ImportWordDocument(t.Context(), engine, []byte("PK\x03\x04 a docx"), "docx"); !errors.Is(err, ErrEnginePreparing) || errors.Is(err, ErrWordImport) {
		t.Fatalf("import: %v, want the engine named as preparing", err)
	}
	if _, err := ExportWordDocument(t.Context(), engine, []byte(`{"body":[]}`)); !errors.Is(err, ErrEnginePreparing) || errors.Is(err, ErrWordExport) {
		t.Fatalf("export: %v, want the engine named as preparing", err)
	}
	if engine.prepared.Load() > 1 {
		t.Fatalf("prepared %d times", engine.prepared.Load())
	}
}
