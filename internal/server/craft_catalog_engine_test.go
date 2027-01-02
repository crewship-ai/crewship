//go:build real_craft_engines

package server

import (
	"os"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

// Exercise discovery against actual CLI modules. GridCraft uses the hosted
// workbook session and has separate integration tests in internal/api.
func TestCraftWASIDiscovery(t *testing.T) {
	for _, tc := range []struct{ app, env string }{
		{"cadcraft", "CRAFT_CADCRAFT_ENGINE"},
		{"figcraft", "FIGCRAFT_ENGINE_WASM"},
		{"wordcraft", "WORDCRAFT_AGENT_TEST_WASM"},
		{"pdfcraft", "PDFCRAFT_WASM"},
	} {
		t.Run(tc.app, func(t *testing.T) {
			path := os.Getenv(tc.env)
			if path == "" {
				t.Fatal("set " + tc.env + " to the packaged WASI module")
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			e, err := craftengine.NewWASM(tc.app, raw, "", craftengine.Limits{MemoryMiB: 1024, Timeout: 2 * time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			checkCraftWASIDiscovery(t, tc.app, e)
		})
	}
}
