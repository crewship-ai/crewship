//go:build real_craft_engines

package pdfcraft_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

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
