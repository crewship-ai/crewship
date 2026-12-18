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
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft/pdfcrafttest"
	"github.com/crewship-ai/crewship/internal/craftassets"
)

// The PdfCraft agent tools on the engine of the built PdfCraft package: the
// same scenarios as internal/craftagent/pdfcraft (PDFCRAFT_WASM), run where
// CI builds the Craft packages (-run CandidateCraftPackages). A missing package fails the gate.
//
//	CREWSHIP_CRAFT_TEST_PACKAGES=/abs/dist go test -tags craftpackages ./internal/server -run CandidateCraftPackagesPdfCraft
func TestCandidateCraftPackagesPdfCraftAgentTools(t *testing.T) {
	isolateCraftPackageCache(t)
	dir := os.Getenv("CREWSHIP_CRAFT_TEST_PACKAGES")
	if dir == "" {
		t.Fatal("set CREWSHIP_CRAFT_TEST_PACKAGES to the directory of the release packages")
	}
	pins, err := os.ReadFile(filepath.Join(dir, "catalog.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(","+strings.TrimSpace(string(pins)), ","+pdfcraft.App+"=") {
		t.Fatal("the catalog does not pin PdfCraft")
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
	f, err := os.Open(filepath.Join(dir, craftassets.AssetName(pdfcraft.App)))
	if err != nil {
		t.Fatal(err)
	}
	p, c, err := out.Install(context.Background(), pdfcraft.App, f)
	f.Close()
	if err != nil || p.Engine == nil {
		t.Fatalf("install PdfCraft: %v", err)
	}
	// Installed, a PDF opens in the real PdfCraft editor, not the preview:
	// a file application profile whose editor the editor origin serves.
	// (The chat file opening on such a profile: internal/api
	// TestChatAttachmentPDFOpensInPdfCraft; in the page: the v5 panel test.)
	t.Run("EditorActivation", func(t *testing.T) {
		if !p.File || p.Workbook || p.Application != pdfcraft.App || p.EditorBundle != c.EditorBundle || !editor.HasBundle(c.EditorBundle) ||
			!strings.HasSuffix(p.EditorURL, "/b/"+c.EditorBundle+"/index.html") {
			t.Fatalf("PdfCraft profile %+v, bundle served %v", p, editor.HasBundle(c.EditorBundle))
		}
	})
	pdfcrafttest.RunEngineScenarios(t, p.Engine)
}
