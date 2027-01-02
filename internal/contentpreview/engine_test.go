//go:build real_craft_engines

package contentpreview

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// The pinned engines draw the sample documents. A variable names the WASI
// module of each; PREVIEW_WORD_DOCUMENT names a Word document in its stored
// form. PREVIEW_OUT, when set, is a folder that gets the pictures.
func TestRealEnginesDrawADocument(t *testing.T) {
	for _, tc := range []struct {
		app, module, document string
		render                func(context.Context, craftengine.Engine, []byte) ([]byte, error)
	}{
		{craftapps.PDF, "PDFCRAFT_WASM", "../../public/craft-samples/form.pdf", RenderPDF},
		{craftapps.CAD, "CRAFT_CADCRAFT_ENGINE", "../../public/craft-samples/apartment.dxf", RenderCAD},
		{craftapps.Word, "WORDCRAFT_AGENT_TEST_WASM", os.Getenv("PREVIEW_WORD_DOCUMENT"), RenderWord},
		{craftapps.Deck, "DECKCRAFT_ENGINE_WASM", "../../cmd/crewship/seeddata/showcase/file/meet-crewship.pptx", func(ctx context.Context, e craftengine.Engine, data []byte) ([]byte, error) {
			if _, err := RenderPresentation(ctx, e, data); err != nil {
				return nil, err
			}
			return RenderSlide(ctx, e, data, 1) // to read, up to 1280 wide
		}},
	} {
		t.Run(tc.app, func(t *testing.T) {
			path := os.Getenv(tc.module)
			if path == "" || tc.document == "" {
				t.Fatalf("set %s and the document, or choose another engine with -run", tc.module)
			}
			module, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			document, err := os.ReadFile(tc.document)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(module)
			e, err := craftengine.NewWASM(tc.app, module, hex.EncodeToString(sum[:]), craftengine.Limits{MemoryMiB: 1024, Timeout: 2 * time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			body, err := tc.render(t.Context(), e, document)
			if err != nil {
				t.Fatal(err)
			}
			out, img := testPicture(t, body)
			seen := map[uint32]bool{}
			for y := range out.Height {
				for x := range out.Width {
					r, _, _, _ := img.At(x, y).RGBA()
					seen[r>>12] = true
				}
			}
			if len(seen) < 2 {
				t.Error("the picture is empty")
			}
			t.Logf("%dx%d, %d bytes, %s", out.Width, out.Height, len(out.Content), time.Since(started))
			if folder := os.Getenv("PREVIEW_OUT"); folder != "" {
				if err := os.WriteFile(folder+"/"+tc.app+".jpg", out.Content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
