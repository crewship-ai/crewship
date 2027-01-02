package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/craftassets/craftassetstest"
)

func TestCraftOfflineCatalog(t *testing.T) {
	t.Setenv("CREWSHIP_CRAFT_COMPILE_CACHE", "0")
	cfg := config.Default()
	n := &cfg.CraftNative
	n.ComponentsDir = t.TempDir()
	n.CatalogDir = t.TempDir()
	old := craftassetstest.Build("wordcraft", "1.0.0", "Old")
	next := craftassetstest.Build("wordcraft", "1.1.0", "New")
	sheet := craftassetstest.Build("gridcraft", "1.0.0", "Sheet")
	n.ComponentPins = craftassets.String(map[string]craftassets.Pin{"gridcraft": sheet.Pin, "wordcraft": old.Pin})
	store := craftassets.Store{Root: n.ComponentsDir}
	if _, err := store.Install(old.Pin, bytes.NewReader(old.Archive)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.CatalogDir, craftassets.AssetName("wordcraft")), next.Archive, 0600); err != nil {
		t.Fatal(err)
	}
	build := componentcatalog.CraftBuild{Application: "wordcraft", Version: next.Pin.Version, ManifestSHA256: next.Pin.ManifestSHA256, EditorSHA256: next.Editor, EngineSHA256: next.EngineSHA256, SourceCommit: strings.Repeat("a", 40), CLI: "wordcraft-cli"}
	bundle := componentcatalog.CraftBundle{SchemaVersion: 1, Protocol: 1, EngineABI: 1, Components: []componentcatalog.CraftBuild{build}}
	apply := func(b componentcatalog.CraftBundle, trusted bool) *craftApps {
		t.Helper()
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(n.CatalogDir, "qualification.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		n.CatalogSHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
		if !trusted {
			n.CatalogSHA256 = strings.Repeat("0", 64)
		}
		return resolveCraftApps(cfg, slog.New(slog.DiscardHandler))
	}
	checkOld := func(a *craftApps) {
		t.Helper()
		if a.catalog.Pins["wordcraft"] != old.Pin || a.catalog.Pins["gridcraft"] != sheet.Pin || len(a.offline) != 0 {
			t.Fatal("failed update changed active catalog")
		}
	}
	savedPins := n.ComponentPins
	n.ComponentPins = "bad-pin"
	if a := apply(bundle, true); len(a.offline) != 0 || len(a.catalog.Pins) != 0 {
		t.Fatal("invalid base catalog must prevent offline activation")
	}
	n.ComponentPins = savedPins
	checkOld(apply(bundle, false))
	bad := bundle
	bad.EngineABI++
	checkOld(apply(bad, true))
	bad = bundle
	bad.Protocol++
	checkOld(apply(bad, true))
	bad = bundle
	bad.Components = []componentcatalog.CraftBuild{build, build}
	checkOld(apply(bad, true))
	bad = bundle
	bad.Components = []componentcatalog.CraftBuild{build}
	bad.Components[0].EngineSHA256 = sheet.EngineSHA256
	checkOld(apply(bad, true))
	bad = bundle
	bad.Components = append(bad.Components, componentcatalog.CraftBuild{Application: "gridcraft", Version: sheet.Pin.Version, ManifestSHA256: sheet.Pin.ManifestSHA256, EditorSHA256: sheet.Editor, EngineSHA256: sheet.EngineSHA256, SourceCommit: strings.Repeat("a", 40), CLI: "gridcraft-cli"})
	checkOld(apply(bad, true))
	n.CatalogApps = "unknown"
	checkOld(apply(bad, true))
	n.CatalogApps = "wordcraft,wordcraft"
	checkOld(apply(bad, true))
	n.CatalogApps = "wordcraft"
	// The catalog contains two apps, but only Word needs a local archive.
	a := apply(bad, true)
	if a.catalog.Pins["wordcraft"] != next.Pin || a.catalog.Pins["gridcraft"] != sheet.Pin || len(a.retainedWord) != 1 || a.retainedWord[0].Pin != old.Pin || !build.Matches(a.installed["wordcraft"]) {
		t.Fatalf("activation or retention failed: %+v", a.catalog)
	}
	n.CatalogApps = ""
	n.CatalogDir = ""
	n.CatalogSHA256 = ""
	checkOld(resolveCraftApps(cfg, slog.New(slog.DiscardHandler)))
}

func TestCraftOfflineStructuralPair(t *testing.T) {
	for _, patch := range []string{"ab7f8e84f9c7a654b70f1166fa6baf2e1925d894dbe33ae98b955cf9eaa523ac", "e83a62279ab44e621b57a3a9c4f37c7a372c93ea343cb75c7031e259bc1f5b74", "17787abf2c06759b6b71f31dfec6e462e0369511f756ba4905a28971f0633a8d", "606f785efb21fc49ea0d8f3f4f0091697ab69af9a5d537e5738485d1ed80525b"} {
		t.Run(patch[:8], func(t *testing.T) { checkCraftOfflineStructuralPair(t, patch) })
	}
}

func checkCraftOfflineStructuralPair(t *testing.T, patch string) {
	b := componentcatalog.CraftBuild{Application: "gridcraft", Version: "0.20.0", ManifestSHA256: strings.Repeat("1", 64), EditorSHA256: strings.Repeat("2", 64), EngineSHA256: strings.Repeat("3", 64), SourceCommit: "fc9fd456b70041e7beced6d295085b83349c3ea3", PatchSHA256: patch}
	inst := &craftassets.Installed{Pin: b.Pin(), Component: craftassets.Component{Application: b.Application, Version: b.Version, Source: craftassets.Source{Commit: b.SourceCommit, PatchSHA256: b.PatchSHA256}, DocumentFormat: craftassets.DocumentFormatWorkbook, Engine: craftassets.File{SHA256: b.EngineSHA256}, Editor: craftassets.Editor{Digest: b.EditorSHA256}}}
	a := &craftApps{}
	if a.structuralGridCraft(inst) {
		t.Fatal("unapproved pair")
	}
	a.catalog.Pins = map[string]craftassets.Pin{"gridcraft": b.Pin()}
	if !a.structuralGridCraft(inst) {
		t.Fatal("release pair not enabled")
	}
	a.catalog.Operator = true
	if a.structuralGridCraft(inst) {
		t.Fatal("arbitrary component override must not enable structural writes")
	}
	a.catalog.Operator = false
	a.offline = map[string]componentcatalog.CraftBuild{"gridcraft": b}
	if !a.structuralGridCraft(inst) {
		t.Fatal("approved pair not enabled")
	}
	inst.Component.Editor.Digest = b.EngineSHA256
	if a.structuralGridCraft(inst) {
		t.Fatal("editor mismatch")
	}
}
