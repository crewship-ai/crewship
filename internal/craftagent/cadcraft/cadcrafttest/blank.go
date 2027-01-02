package cadcrafttest

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// BlankDrawing draws in the drawing an agent starts from (craftapps.Blank):
// a layer first, while there is nothing to see, then shapes far apart. Every
// save opens on the whole drawing.
func BlankDrawing(t *testing.T, e craftengine.Engine, blank []byte) {
	t.Helper()
	h := newHarness(e, blank)
	for i, step := range []struct {
		tool, params string
		drawn        bool
	}{
		{"layer.new", `{"name":"PLATE"}`, false},
		{"pline", `{"vertices":[[0,0],[100,0],[100,50],[0,50]],"closed":true}`, true},
		{"circle", `{"center":[50,25],"radius":10}`, true},
		{"line", `{"points":[[0,0],[4000,3000]]}`, true},
	} {
		head := int64(i + 1)
		out := h.call(true, step.tool, step.params, head, "blank-"+step.tool)
		if out.Status != craftagent.StatusSaved || out.Version != head+1 {
			t.Fatalf("%s in an empty drawing: %+v %+v", step.tool, out, out.Refusal)
		}
		drawn, shown := cadcraft.OpensOnDrawing(h.store.Versions[head])
		if drawn != step.drawn || drawn && !shown {
			t.Fatalf("after %s: drawn %v, opens on the drawing %v", step.tool, drawn, shown)
		}
	}
}
