//go:build real_craft_engines

package cadcraft_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft/cadcrafttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// These tests run the pinned CADCraft engine through the real Service
// pipeline. The engine is not in the repository: CRAFT_CADCRAFT_ENGINE names
// cadcraft-cli built from the pin and patch of tools/craft-components, either
// the WASI module the package ships (…/wasm32-wasip1/release/cadcraft-cli.wasm,
// run in wazero as the server does) or a native build.
func testEngine(t *testing.T) craftengine.Engine {
	t.Helper()
	path := os.Getenv("CRAFT_CADCRAFT_ENGINE")
	if path == "" {
		t.Fatal("CRAFT_CADCRAFT_ENGINE is not set")
	}
	if strings.HasSuffix(path, ".wasm") {
		module, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		e, err := craftengine.NewWASM(craftapps.CAD, module, "", craftengine.Limits{MemoryMiB: 1024, Timeout: 2 * time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e, err := craftengine.NewNative(craftapps.CAD, path, "")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// The scenarios live in cadcrafttest so the release package gate runs the
// same ones on the engine CI builds (internal/server, -tags craftpackages).
func TestReferenceScenarioMovesTheBathroomDoor(t *testing.T) {
	cadcrafttest.ReferenceScenario(t, testEngine(t), apartment(t))
}

func TestTextAndLayerEditsKeepTheRest(t *testing.T) {
	cadcrafttest.TextAndLayerEdits(t, testEngine(t), apartment(t))
}

func TestAgentDrawsInABlankDrawing(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.CAD)
	cadcrafttest.BlankDrawing(t, testEngine(t), blank)
}

func TestADimensionedLineCanBeEdited(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.CAD)
	cadcrafttest.DimensionedLine(t, testEngine(t), blank)
}

func TestARoomIsDrawnInOneCall(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.CAD)
	cadcrafttest.RoomInOneCall(t, testEngine(t), blank)
}

func TestAgentVerifiesTheDoorBeforeMoving(t *testing.T) {
	cadcrafttest.VerifyBeforeMove(t, testEngine(t), apartment(t))
}

func apartment(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/apartment-foreign.dxf")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// "Posuň vybrané dveře o 20 cm doprava." on the handover sample itself
// (testdata/apartment.dxf = examples/apartment.dxf of CADCraft). With
// CRAFT_CADCRAFT_EVIDENCE=<file> the evidence is written there as JSON.
func TestSelectedDoorMovesRight(t *testing.T) {
	ev := cadcrafttest.SelectedDoorRight(t, testEngine(t), sample(t, "apartment.dxf"))
	writeEvidence(t, ev)
}

func sample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeEvidence(t *testing.T, ev any) {
	t.Helper()
	path := os.Getenv("CRAFT_CADCRAFT_EVIDENCE")
	if path == "" {
		return
	}
	b, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
