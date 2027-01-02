package figcraft_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft/figcrafttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// writer stands in for the engine and saves as the pinned FigCraft does: a
// document still called "Untitled" is named after the file it was opened
// from, and a page without layers gets no thumbnail. drops is a layer each
// save leaves out.
type writer struct {
	doc   map[string]any
	drops string
}

func (w *writer) Application() string { return figcraft.App }
func (w *writer) Runtime() string     { return craftengine.RuntimeWASM }
func (w *writer) SHA256() string      { return strings.Repeat("f", 64) }
func (w *writer) Root(string) string  { return craftengine.GuestRoot }

func (w *writer) Run(_ context.Context, dir string, args []string, stdout, _ io.Writer) error {
	if args[0] == "commands" {
		var list []map[string]any
		for _, tool := range craftagent.MustPolicy(figcraft.App).Tools {
			list = append(list, map[string]any{"id": tool.EngineName(), "label": tool.Name, "undoable": tool.Access == craftagent.AccessWrite})
		}
		return json.NewEncoder(stdout).Encode(list)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "s.json"))
	if err != nil {
		return err
	}
	var steps []struct {
		Command string
		Params  map[string]any
	}
	if err := json.Unmarshal(raw, &steps); err != nil {
		return err
	}
	for i, st := range steps {
		result, err := w.step(st.Command, st.Params)
		if err != nil {
			return err
		}
		if err := json.NewEncoder(stdout).Encode(map[string]any{"step": i, "command": st.Command, "ok": true, "result": result}); err != nil {
			return err
		}
	}
	return nil
}

func (w *writer) nodes() map[string]any { return w.doc["nodes"].(map[string]any) }

func (w *writer) step(command string, p map[string]any) (any, error) {
	switch command {
	case "file.open":
		file, err := base64.StdEncoding.DecodeString(p["data"].(string))
		if err != nil {
			return nil, err
		}
		z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
		if err != nil {
			return nil, err
		}
		r, err := z.Open("document.json")
		if err != nil {
			return nil, err
		}
		defer r.Close()
		w.doc = nil
		if err := json.NewDecoder(r).Decode(&w.doc); err != nil {
			return nil, err
		}
		if w.doc["name"] == "Untitled" || w.doc["name"] == "" {
			w.doc["name"] = strings.TrimSuffix(path.Base(p["name"].(string)), ".figcraft")
		}
		return map[string]any{}, nil
	case "file.saveAs":
		delete(w.nodes(), w.drops)
		var out bytes.Buffer
		z := zip.NewWriter(&out)
		doc, _ := z.Create("document.json")
		if err := json.NewEncoder(doc).Encode(w.doc); err != nil {
			return nil, err
		}
		if len(w.nodes()) > 1 {
			thumb, _ := z.Create("thumbnail.png")
			_, _ = fmt.Fprintf(thumb, "picture of %d layers", len(w.nodes()))
		}
		if err := z.Close(); err != nil {
			return nil, err
		}
		return map[string]any{"data": base64.StdEncoding.EncodeToString(out.Bytes())}, nil
	case "node.create":
		id := len(w.nodes()) + 1
		w.nodes()[strconv.Itoa(id)] = map[string]any{"id": id, "name": p["name"], "type": p["type"]}
		return map[string]any{"id": id}, nil
	case "node.set":
		for _, id := range p["ids"].([]any) {
			w.nodes()[fmt.Sprint(id)].(map[string]any)["name"] = p["props"].(map[string]any)["name"]
		}
		return map[string]any{}, nil
	case "node.find":
		ids := []any{}
		for _, n := range w.nodes() {
			if n := n.(map[string]any); p["name"] != nil && n["name"] == p["name"] {
				ids = append(ids, n["id"])
			}
		}
		return map[string]any{"ids": ids, "layers": []any{p["name"]}}, nil
	case "page.list":
		return []any{map[string]any{"id": 1}}, nil
	case "component.list":
		return []any{}, nil
	}
	return map[string]any{}, nil
}

func blankDocument(t *testing.T) []byte {
	t.Helper()
	_, blank, ok := craftapps.Blank(craftapps.Fig)
	if !ok {
		t.Fatal("no empty document")
	}
	return blank
}

func TestAgentDrawsInABlankDocument(t *testing.T) {
	figcrafttest.BlankDocument(t, &writer{}, blankDocument(t))
}

// A save that leaves a layer out is refused as before, and nothing is saved.
func TestALostLayerIsStillRefused(t *testing.T) {
	svc, store, _, _, _ := craftagenttest.Service(figcraft.App, blankDocument(t))
	e := &writer{}
	a := craftagent.EngineScoped{Adapter: &figcraft.Adapter{Engine: craftagent.ContextEngine}, Engine: e}
	create := func(name string, head int64) craftagent.Outcome {
		b := craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "a", CrewID: "c", RunID: "r", ChatID: "ch", MessageID: "m", Source: craftagent.SourceAttached, Write: true,
			Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: figcraft.App, Format: figcraft.Format, Name: "a.figcraft", Head: head}}
		return svc.Call(context.Background(), a, b, craftagent.Call{Tool: "node.create", Params: json.RawMessage(`{"type":"frame","name":"` + name + `","parent":1}`), BaseVersion: head, RequestID: name})
	}
	if out := create("Card", 1); out.Status != craftagent.StatusSaved {
		t.Fatalf("first layer: %+v", out)
	}
	e.drops = "2"
	out := create("Badge", 2)
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity {
		t.Fatalf("a save without the first layer: %+v", out)
	}
	if detail, _ := json.Marshal(out.Refusal); !strings.Contains(string(detail), "document.json/nodes/2") {
		t.Fatalf("the refusal does not name the layer: %s", detail)
	}
	if len(store.Versions) != 2 {
		t.Fatalf("%d versions", len(store.Versions))
	}
}
