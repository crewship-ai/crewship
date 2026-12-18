//go:build craftpackages

package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent/wordcraft/wordcrafttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// The WordCraft agent tools' reference scenario („Přeformuluj druhý odstavec
// a zachovej jeho formátování.“) on the WordCraft engine of a release package,
// in the same run as TestCandidateCraftPackagesInstallAndRun:
//
//	CREWSHIP_CRAFT_TEST_PACKAGES=/abs/dist go test -tags craftpackages ./internal/server -run CandidateCraftPackages
//
// It runs on a package built with or without the import-loss record
// (importDropped): an engine without it imports and edits a clean document
// the same way, and the server finds ignorable markup it left out itself, so
// the agent still refuses to write rich.docx. With CRAFT_WORDCRAFT_EVIDENCE set, the evidence is written
// there and the saved .docx next to it.
func TestCandidateCraftPackagesWordCraftAgentTools(t *testing.T) {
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
	pin, ok := pins[craftapps.Word]
	if !ok {
		t.Fatal("the catalog pins no WordCraft package")
	}
	archive, err := os.Open(filepath.Join(dir, craftassets.AssetName(craftapps.Word)))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	installed, err := (&craftassets.Store{Root: t.TempDir()}).Install(pin, archive)
	if err != nil {
		t.Fatal(err)
	}
	c := installed.Component
	engine, err := craftengine.NewLazyWASM(c.Application, c.Engine.SHA256, installed.EngineLoader(), craftengine.Limits{MemoryMiB: 1024, Timeout: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close(context.Background()) })
	sample, err := os.ReadFile("../craftagent/wordcraft/testdata/formatted-brief.docx")
	if err != nil {
		t.Fatal(err)
	}
	rich, err := os.ReadFile("../craftagent/wordcraft/testdata/rich.docx")
	if err != nil {
		t.Fatal(err)
	}
	var dropped any
	t.Run("ignorable markup refused", func(t *testing.T) { dropped = wordcrafttest.RefusesIgnorableLoss(t, engine, rich, sample) })
	ev := wordcrafttest.KeepFormatting(t, engine, sample)
	if path := os.Getenv("CRAFT_WORDCRAFT_EVIDENCE"); path != "" {
		b, _ := json.MarshalIndent(map[string]any{"engine": pin, "evidence": ev, "rich_docx_import_dropped": dropped, "rich_docx_write": "refused lost_fidelity"}, "", "  ")
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".v2.docx", ev.Saved, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
