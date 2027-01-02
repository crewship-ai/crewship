package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

func importWithModule(t *testing.T, root string) (*craftNativeImports, CraftNativeDocumentProfile) {
	t.Helper()
	im := (&craftNativeDocumentsHTTP{}).importer()
	im.tempRoot = root
	return im, CraftNativeDocumentProfile{Application: "gridcraft", CLISHA256: strings.Repeat("b", 64),
		EngineModule: &EngineModuleSource{Load: func() ([]byte, error) { return []byte("module"), nil }}}
}

func importFiles(t *testing.T, root string) int {
	t.Helper()
	list, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// Stopping the server removes the module file the imports wrote, but only once
// the conversion reading it has ended.
func TestCraftNativeImportsCloseRemovesModule(t *testing.T) {
	root := t.TempDir()
	im, profile := importWithModule(t, root)
	d := &craftNativeDocumentsHTTP{imports: im}
	if _, err := im.launch(profile); err != nil || importFiles(t, root) != 1 {
		t.Fatalf("launch: %v, %d directories", err, importFiles(t, root))
	}
	im.active = 1
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := d.closeEngines(ctx); !errors.Is(err, context.DeadlineExceeded) || importFiles(t, root) != 1 {
		t.Fatalf("closed under a conversion: %v, %d directories", err, importFiles(t, root))
	}
	if im.admitLocked("person", "workspace") {
		t.Fatal("a stopping server admitted a conversion")
	}
	im.mu.Lock()
	im.active = 0
	im.mu.Unlock()
	for range 2 {
		if err := d.closeEngines(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := importFiles(t, root); n != 0 {
		t.Fatalf("%d directories left after close", n)
	}
}

func TestCraftNativeImportsCloseBeforeUse(t *testing.T) {
	root := t.TempDir()
	im, profile := importWithModule(t, root)
	if err := im.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := im.launch(profile); !errors.Is(err, craftengine.ErrUnavailable) || importFiles(t, root) != 0 {
		t.Fatalf("launch after close: %v, %d directories", err, importFiles(t, root))
	}
	if err := (*craftNativeDocumentsHTTP)(nil).closeEngines(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCraftNativeImportsFailedModuleWrite(t *testing.T) {
	im, profile := importWithModule(t, filepath.Join(t.TempDir(), "missing"))
	if _, err := im.launch(profile); !errors.Is(err, craftengine.ErrUnavailable) {
		t.Fatalf("launch without a directory: %v", err)
	}
	if err := im.close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
