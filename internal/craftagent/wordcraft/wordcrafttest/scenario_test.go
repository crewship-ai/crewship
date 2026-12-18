//go:build real_craft_engines

package wordcrafttest_test

import (
	"os"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent/wordcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/wordcraft/wordcrafttest"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// The reference scenario on the WASI module WORDCRAFT_AGENT_TEST_WASM names.
func TestKeepFormattingOnTheWASIEngine(t *testing.T) {
	path := os.Getenv("WORDCRAFT_AGENT_TEST_WASM")
	if path == "" {
		t.Fatal("WORDCRAFT_AGENT_TEST_WASM names no WordCraft engine module")
	}
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	e, err := craftengine.NewWASM(wordcraft.App, module, "", craftengine.Limits{Timeout: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	sample, err := os.ReadFile("../testdata/formatted-brief.docx")
	if err != nil {
		t.Fatal(err)
	}
	wordcrafttest.KeepFormatting(t, e, sample)
	rich, err := os.ReadFile("../testdata/rich.docx")
	if err != nil {
		t.Fatal(err)
	}
	wordcrafttest.RefusesIgnorableLoss(t, e, rich, sample)
}
