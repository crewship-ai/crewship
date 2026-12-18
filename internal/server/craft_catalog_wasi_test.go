//go:build craftpackages || real_craft_engines

package server

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/wordcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

func checkCraftWASIDiscovery(t *testing.T, app string, e craftengine.Engine) {
	t.Helper()
	ctx := craftagent.WithEngine(t.Context(), e)
	var adapter craftagent.Adapter
	switch app {
	case "cadcraft":
		adapter = cadcraft.New(e)
	case "wordcraft":
		adapter = &wordcraft.Adapter{Engine: craftagent.ContextEngine}
	case "pdfcraft":
		adapter = pdfcraft.New(craftagent.ContextEngine, nil)
	case "figcraft":
		adapter = &figcraft.Adapter{Engine: craftagent.ContextEngine}
	default:
		t.Fatalf("missing discovery test adapter for %s", app)
	}
	svc, _, _, _, _ := craftagenttest.Service(app, []byte("unused"))
	b := craftagent.Binding{WorkspaceID: "ws", Document: craftagent.Document{WorkspaceID: "ws", PageID: "doc", Head: 1}}
	b.Document.App, b.Document.Format = app, map[string]string{"cadcraft": "dxf", "figcraft": "figcraft", "wordcraft": "docx", "pdfcraft": "pdf"}[app]
	for _, write := range []bool{false, true} {
		b.Write = write
		seen := map[string]bool{}
		for offset := 0; ; {
			page, err := svc.Tools(ctx, adapter, b, craftagent.Query{Limit: 5, Offset: offset, Withheld: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Tools {
				if seen[item.Name] || (!write && item.Access != craftagent.AccessRead) {
					t.Fatalf("unexpected tool %s", item.Name)
				}
				seen[item.Name] = true
				result, err := svc.Tools(ctx, adapter, b, craftagent.Query{Tool: item.Name})
				if err != nil || len(result.Tools) != 1 || result.Tools[0] != item {
					t.Fatalf("invalid lookup %s: %v", item.Name, err)
				}
				schema, err := json.Marshal(result.Schemas[item.Name])
				var obj struct {
					Input map[string]any `json:"input_schema"`
				}
				if err != nil || json.Unmarshal(schema, &obj) != nil || obj.Input == nil {
					t.Errorf("%s missing schema", item.Name)
				}
			}
			if page.NextOffset == 0 {
				if page.Total != len(seen) {
					t.Fatal("wrong total")
				}
				break
			}
			if page.NextOffset <= offset {
				t.Fatal("cursor did not advance")
			}
			offset = page.NextOffset
		}
		for _, pt := range craftagent.MustPolicy(app).Tools {
			want := pt.Blocked == "" && (write || pt.Access == craftagent.AccessRead)
			if seen[pt.Name] != want {
				t.Errorf("tool %s visible=%t, want %t", pt.Name, seen[pt.Name], want)
			}
		}
		t.Logf("write=%v discovered %d tools on %s", write, len(seen), e.SHA256())
	}
}
