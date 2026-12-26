//go:build real_craft_engines

package pdfcraft_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft/pdfcrafttest"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// cliEngine runs a native pdfcraft-cli as a process (development only; the
// release runs the WASI module in process).
type cliEngine struct{ path, sha string }

func (e cliEngine) Application() string    { return "pdfcraft" }
func (e cliEngine) Runtime() string        { return craftengine.RuntimeNative }
func (e cliEngine) SHA256() string         { return e.sha }
func (e cliEngine) Root(dir string) string { return dir }
func (e cliEngine) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, e.path, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.Env = dir, stdout, stderr, []string{"HOME=" + dir, "LANG=C.UTF-8"}
	if err := cmd.Run(); err != nil {
		return craftengine.ErrFailed
	}
	return nil
}

// realEngine is the pinned PdfCraft named by PDFCRAFT_WASM (the WASI module,
// run as the release runs it) or PDFCRAFT_CLI (a native build).
func realEngine(t *testing.T) craftengine.Engine {
	t.Helper()
	if path := os.Getenv("PDFCRAFT_WASM"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		e, err := craftengine.NewWASM("pdfcraft", raw, hex.EncodeToString(sum[:]), craftengine.Limits{MemoryMiB: 1024, Timeout: 3 * time.Minute, Concurrency: 1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.Close(context.Background()) })
		return e
	}
	if path := os.Getenv("PDFCRAFT_CLI"); path != "" {
		return cliEngine{path: path, sha: strings.Repeat("c", 64)}
	}
	t.Fatal("set PDFCRAFT_WASM or PDFCRAFT_CLI to run the pinned PdfCraft")
	return nil
}

// The pinned PdfCraft through the Service: the reference scenario "Zvýrazni
// část dokumentu o splatnosti", a form and a page, a signed PDF.
func TestRealEngine(t *testing.T) {
	pdfcrafttest.RunEngineScenarios(t, realEngine(t))
}

// The font of the invoice has no č: text_replace says so and saves nothing,
// and text_edit writes it.
func TestReplaceNamesWhatTheRealFontLacks(t *testing.T) {
	e := realEngine(t)
	base, err := os.ReadFile("pdfcrafttest/testdata/invoice.pdf")
	if err != nil {
		t.Fatal(err)
	}
	a := &pdfcraft.Adapter{Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) { return e, nil }}
	doc := craftagent.Document{App: "pdfcraft", Format: "pdf", Name: "invoice", Head: 1}
	_, err = a.Write(t.Context(), doc, craftagent.Call{Tool: "text_replace", Params: json.RawMessage(`{"find":"14 dni","replace":"52 dní, 9 Kč"}`)}, base)
	r := craftagent.AsRefusal(err)
	if r == nil {
		t.Fatal("accepted")
	}
	if detail, _ := json.Marshal(r.Detail); !strings.Contains(string(detail), `"missing":["č"]`) {
		t.Errorf("%s %+v", detail, r)
	}
	cand, err := a.Write(t.Context(), doc, craftagent.Call{Tool: "text_edit", Params: json.RawMessage(`{"page":1,"paragraph":1,"text":"9 Kč"}`)}, base)
	if err != nil {
		t.Fatal(craftagent.AsRefusal(err))
	}
	text, err := a.Read(t.Context(), doc, craftagent.Call{Tool: "text_extract", Params: json.RawMessage(`{}`)}, cand.Bytes)
	if err != nil || !strings.Contains(string(text), "9 Kč") {
		t.Errorf("%s %v", text, err)
	}
}
