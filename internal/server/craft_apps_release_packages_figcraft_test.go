//go:build craftpackages

package server

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft/figcrafttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftassets"
)

// The FigCraft agent tools on the engine of the built FigCraft package,
// installed through the server's own install path (the profile engine the
// host binds to each call): the same scenarios as
// internal/craftagent/figcraft (FIGCRAFT_ENGINE_WASM), run where CI builds the
// Craft packages (-run CandidateCraftPackages).
//
//	CREWSHIP_CRAFT_TEST_PACKAGES=/abs/dist go test -tags craftpackages ./internal/server -run CandidateCraftPackagesFigCraft
func TestCandidateCraftPackagesFigCraftAgentTools(t *testing.T) {
	isolateCraftPackageCache(t)
	dir := os.Getenv("CREWSHIP_CRAFT_TEST_PACKAGES")
	if dir == "" {
		t.Fatal("set CREWSHIP_CRAFT_TEST_PACKAGES to the directory of the release packages")
	}
	pins, err := os.ReadFile(filepath.Join(dir, "catalog.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(","+strings.TrimSpace(string(pins)), ","+figcraft.App+"=") {
		t.Fatal("the catalog does not pin FigCraft")
	}
	cfg := config.Default()
	cfg.Server.Host = "127.0.0.1"
	cfg.CraftNative.ComponentsDir = t.TempDir()
	cfg.CraftNative.ComponentPins = strings.TrimSpace(string(pins))
	logger := slog.New(slog.DiscardHandler)
	craft := resolveCraftApps(cfg, logger)
	editor := newEditorOrigin(cfg, craft, logger)
	out, err := nativeCraftHTTPConfig(cfg, craft, editor)
	if err != nil || out.Install == nil {
		t.Fatalf("native config: %v", err)
	}
	// Registered before the package is installed (installed at run time below).
	if _, ok := craftAgentRegistry(out, nil).Lookup(figcraft.App); !ok {
		t.Fatal("FigCraft adapter not registered")
	}
	f, err := os.Open(filepath.Join(dir, craftassets.AssetName(figcraft.App)))
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := out.Install(context.Background(), figcraft.App, f)
	f.Close()
	if err != nil || p.Engine == nil || p.Application != figcraft.App {
		t.Fatalf("install FigCraft: %v", err)
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	t.Run("reference", func(t *testing.T) {
		figcrafttest.Scenario(t, p.Engine, read("../../public/craft-samples/glass-and-vectors.figcraft"))
	})
	t.Run("blank document", func(t *testing.T) {
		_, blank, _ := craftapps.Blank(craftapps.Fig)
		figcrafttest.BlankDocument(t, p.Engine, blank)
	})
	t.Run("button instance", func(t *testing.T) {
		figcrafttest.ButtonInstance(t, p.Engine, read("../craftagent/figcraft/testdata/button-component.figcraft"))
	})
	t.Run("button instance override", func(t *testing.T) {
		figcrafttest.ButtonInstanceOverride(t, p.Engine, read("../craftagent/figcraft/testdata/button-component.figcraft"))
	})
	t.Run("unknown content", func(t *testing.T) {
		figcrafttest.RefusesUnknownContent(t, p.Engine, read("../craftagent/figcraft/testdata/unk.figcraft"))
	})
}
