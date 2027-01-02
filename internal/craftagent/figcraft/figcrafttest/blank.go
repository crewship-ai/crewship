package figcrafttest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// BlankDocument draws in the document an agent starts from (craftapps.Blank):
// each step is saved as the next version, reads back, and the document keeps
// its name.
func BlankDocument(t *testing.T, engine craftengine.Engine, blank []byte) {
	t.Helper()
	svc, store, _, _, _ := craftagenttest.Service(figcraft.App, blank)
	a := craftagent.EngineScoped{Adapter: &figcraft.Adapter{Engine: craftagent.ContextEngine}, Engine: engine}
	b := binding()
	name := documentName(t, blank)
	for i, params := range []string{
		`{"type":"frame","name":"Card","parent":1,"x":0,"y":0,"width":320,"height":200,"props":{"fill":"#2255FF"}}`,
		`{"type":"rectangle","name":"Badge","parent":1,"x":400,"y":0,"width":80,"height":40}`,
	} {
		head := int64(i + 1)
		b.Document.Head = head
		out := call(svc, a, b, "node.create", params, head, "blank-"+itoa(head))
		if out.Status != craftagent.StatusSaved || out.Version != head+1 {
			t.Fatalf("edit %d of an empty document: %s %s", i+1, out.Status, mustJSON(out.Refusal))
		}
		_, saved, _ := store.Head(context.Background(), b)
		if got := documentName(t, saved); got != name {
			t.Fatalf("edit %d renamed the document %q to %q", i+1, name, got)
		}
	}
	// Opened again, both layers are there and can be changed.
	b.Document.Head = 3
	find := func(name string) int64 {
		out := call(svc, a, b, "node.find", `{"name":"`+name+`"}`, 0, "")
		var found struct{ IDs []int64 }
		if json.Unmarshal(out.Result, &found) != nil || len(found.IDs) != 1 {
			t.Fatalf("%s after reopening: %s %s", name, out.Result, mustJSON(out.Refusal))
		}
		return found.IDs[0]
	}
	card, badge := find("Card"), find("Badge")
	if card == badge {
		t.Fatalf("both layers are %d", card)
	}
	out := call(svc, a, b, "node.set", `{"ids":[`+itoa(card)+`],"props":{"name":"Panel"}}`, 3, "blank-set")
	if out.Status != craftagent.StatusSaved {
		t.Fatalf("changing a layer after reopening: %s %s", out.Status, mustJSON(out.Refusal))
	}
}

func documentName(t *testing.T, file []byte) string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	r, err := z.Open("document.json")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	var d struct{ Name string }
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d.Name
}
