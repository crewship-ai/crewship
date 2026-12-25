//go:build craftpackages

package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft/cadcrafttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// The CadCraft agent tools' reference scenarios on the CADCraft engine of the
// release package CI builds from this recipe (the pin and patch of
// tools/craft-components), in the same run as
// TestCandidateCraftPackagesInstallAndRun:
//
//	CREWSHIP_CRAFT_TEST_PACKAGES=/abs/dist go test -tags craftpackages ./internal/server -run CandidateCraftPackages
//
// The package's own tests run the same scenarios on CRAFT_CADCRAFT_ENGINE.
func TestCandidateCraftPackagesCadCraftAgentTools(t *testing.T) {
	isolateCraftPackageCache(t)
	dir := os.Getenv("CREWSHIP_CRAFT_TEST_PACKAGES")
	if dir == "" {
		t.Fatal("set CREWSHIP_CRAFT_TEST_PACKAGES to the directory of the release packages")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "catalog.txt"))
	if err != nil {
		t.Fatal(err)
	}
	pins, err := craftassets.ParsePins(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	pin, ok := pins[craftapps.CAD]
	if !ok {
		t.Fatal("the catalog pins no CADCraft package")
	}
	archive, err := os.Open(filepath.Join(dir, craftassets.AssetName(craftapps.CAD)))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	installed, err := (&craftassets.Store{Root: t.TempDir()}).Install(pin, archive)
	if err != nil {
		t.Fatal(err)
	}
	c := installed.Component
	limits := craftengine.Limits{MemoryMiB: 1024, Timeout: 2 * time.Minute}
	wasm, err := craftengine.NewLazyWASM(c.Application, c.Engine.SHA256, installed.EngineLoader(), limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wasm.Close(context.Background()) })
	// Exactly the server's choice (D17: the server runs a worker process,
	// which the adapter once took for a native engine and opened by path).
	engine := craftServerEngine(c.Application, c.Engine.SHA256, wasm, installed.EngineLoader(), limits)
	if st, ok := engine.(craftengine.StatusReporter); !ok || st.Status().Degraded || engine.Runtime() != craftengine.RuntimeProcess {
		t.Fatalf("the server would run %s here, not the worker process", engine.Runtime())
	}
	apartment, err := os.ReadFile("../craftagent/cadcraft/testdata/apartment-foreign.dxf")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("door", func(t *testing.T) { cadcrafttest.ReferenceScenario(t, engine, apartment) })
	t.Run("text and layers", func(t *testing.T) { cadcrafttest.TextAndLayerEdits(t, engine, apartment) })
	t.Run("blank drawing", func(t *testing.T) {
		_, blank, _ := craftapps.Blank(craftapps.CAD)
		cadcrafttest.BlankDrawing(t, engine, blank)
	})
	t.Run("verify before move", func(t *testing.T) { cadcrafttest.VerifyBeforeMove(t, engine, apartment) })
	sample, err := os.ReadFile("../craftagent/cadcraft/testdata/apartment.dxf")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("selected door right", func(t *testing.T) {
		ev := cadcrafttest.SelectedDoorRight(t, engine, sample)
		if path := os.Getenv("CRAFT_CADCRAFT_EVIDENCE"); path != "" {
			b, _ := json.MarshalIndent(map[string]any{"engine": pin, "evidence": ev}, "", "  ")
			if err := os.WriteFile(path, b, 0o644); err != nil {
				t.Fatal(err)
			}
			for _, v := range ev.Variants {
				if v.Saved == nil {
					continue
				}
				if err := os.WriteFile(path+"."+v.Tool+".v2.dxf", v.Saved, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}
