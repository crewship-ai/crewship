//go:build real_craft_engines

package figcraft_test

import (
	"os"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft/figcrafttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// The pinned engine runs only where its module is given: FIGCRAFT_ENGINE_WASM
// is the figcraft/engine.wasm of the qualified package (decompressed). It is a
// heavy test (the module compiles on first run). CI runs the same scenarios on
// the package it builds (internal/server, -tags craftpackages).
func pinnedEngine(t *testing.T) craftengine.Engine {
	t.Helper()
	p := os.Getenv("FIGCRAFT_ENGINE_WASM")
	if p == "" {
		t.Fatal("FIGCRAFT_ENGINE_WASM not set")
	}
	module, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	e, err := craftengine.NewWASM(figcraft.App, module, os.Getenv("FIGCRAFT_ENGINE_SHA256"), craftengine.Limits{MemoryMiB: 1024, Timeout: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func file(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPinnedEngineThroughTheService(t *testing.T) {
	figcrafttest.Scenario(t, pinnedEngine(t), file(t, "../../../public/craft-samples/glass-and-vectors.figcraft"))
}

func TestPinnedEngineDrawsInABlankDocument(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.Fig)
	figcrafttest.BlankDocument(t, pinnedEngine(t), blank)
}

func TestPinnedEngineRefusesAFileItWouldCut(t *testing.T) {
	figcrafttest.RefusesUnknownContent(t, pinnedEngine(t), file(t, "testdata/unk.figcraft"))
}

func TestPinnedEngineButtonInstance(t *testing.T) {
	figcrafttest.ButtonInstance(t, pinnedEngine(t), file(t, "testdata/button-component.figcraft"))
}

func TestPinnedEngineButtonInstanceOverride(t *testing.T) {
	figcrafttest.ButtonInstanceOverride(t, pinnedEngine(t), file(t, "testdata/button-component.figcraft"))
}
