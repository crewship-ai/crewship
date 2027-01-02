package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// moduleEngine is the engine the server holds for an installed package: a
// worker process, with the in-process engine behind it.
func moduleEngine(t *testing.T, app string) craftengine.Engine {
	t.Helper()
	module := []byte("module of " + app)
	sum := sha256.Sum256(module)
	digest, load := hex.EncodeToString(sum[:]), func() ([]byte, error) { return module, nil }
	wasm, err := craftengine.NewLazyWASM(app, digest, load, craftengine.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	proc, err := craftengine.NewProcess(app, digest, "/nonexistent/server", nil, load, craftengine.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := craftengine.NewFallback(proc, wasm, nil)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// Stopping the server removes the module of every editor it serves and of the
// earlier Word versions it keeps, and none of them, not even one whose
// preparation was still queued or a worker for cards, writes it again.
func TestCloseEnginesRemovesEveryEditorsModule(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	d := newCraftNativeDocumentsHTTP(nil, nil)
	for _, app := range craftapps.Applications {
		d.profiles[app] = CraftNativeDocumentProfile{Application: app, Engine: moduleEngine(t, app)}
	}
	retained := moduleEngine(t, "wordcraft")
	d.retainedWord[craftNativeDocumentPin{sha256: "earlier"}] = qualifiedNativeDocumentProfile{profile: CraftNativeDocumentProfile{Application: "wordcraft", Engine: retained}}
	engines := []craftengine.Engine{retained}
	for _, p := range d.profiles {
		engines = append(engines, p.Engine)
	}
	prepare := func(ctx context.Context, e craftengine.Engine) error { return e.(craftengine.Preparer).Prepare(ctx) }
	for _, e := range engines {
		// No compile cache in a test, so the module file is all there is.
		if err := prepare(t.Context(), e); !errors.Is(err, craftengine.ErrNotCompiled) {
			t.Fatalf("%s: %v", e.Application(), err)
		}
	}
	if n := importFiles(t, root); n != len(craftapps.Applications)+1 {
		t.Fatalf("%d modules for %d editors and an earlier Word", n, len(craftapps.Applications))
	}
	if err := d.closeEngines(t.Context()); err != nil {
		t.Fatal(err)
	}
	background := craftengine.Background(t.Context())
	for _, e := range engines {
		for _, err := range []error{prepare(t.Context(), e), prepare(background, e),
			e.Run(t.Context(), root, nil, io.Discard, io.Discard), e.Run(background, root, nil, io.Discard, io.Discard)} {
			if !errors.Is(err, craftengine.ErrClosed) {
				t.Errorf("%s after close: %v", e.Application(), err)
			}
		}
	}
	if n := importFiles(t, root); n != 0 {
		t.Fatalf("%d modules left", n)
	}
}
