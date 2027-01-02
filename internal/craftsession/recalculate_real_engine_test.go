//go:build real_craft_engines

package craftsession

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

func TestRecalculateRealEngine(t *testing.T) {
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	if path == "" {
		t.Fatal("set GRIDCRAFT_ENGINE_WASM to the GridCraft module from the CI package")
	}
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(module)
	m := NewManager(Config{Launch: ExecLauncher("gridcraft", path, hex.EncodeToString(sum[:]), 2048), TempRoot: t.TempDir(), MaxSessions: 1})
	defer m.Close()
	file := recalculateBook(t, "It's", recalculateRow("20+1", "A1*2", `"a"&amp;"b"`, "1&gt;0", "1/0"))
	report, err := sheetresults.Scan(file)
	if err != nil {
		t.Fatal(err)
	}
	out, done, err := m.Recalculate(t.Context(), file, report, everyFormula, everyFormula, noFunction)
	if err != nil || !reflect.DeepEqual(done, sheetresults.Written{Changed: 5}) {
		t.Fatalf("%+v %v", done, err)
	}
	got := recalculateCells(t, out)
	for _, want := range []string{`<f>20+1</f><v>21</v>`, `<f>A1*2</f><v>42</v>`, `<v>ab</v>`, `<f>1&gt;0</f><v>1</v>`, `<v>#DIV/0!</v>`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if after, err := sheetresults.Scan(out); err != nil || after.Needed() {
		t.Fatalf("after: %+v %v", after, err)
	}
}
