package cadcraft

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

type registryEngine struct{ commands []engineCommand }

func (registryEngine) Application() string    { return "cadcraft" }
func (registryEngine) SHA256() string         { return "registry" }
func (registryEngine) Runtime() string        { return craftengine.RuntimeNative }
func (registryEngine) Root(dir string) string { return dir }
func (e registryEngine) Run(_ context.Context, _ string, args []string, out, _ io.Writer) error {
	if !slices.Equal(args, []string{"commands", "--compact"}) {
		return fmt.Errorf("unexpected CLI arguments %q", args)
	}
	return json.NewEncoder(out).Encode(e.commands)
}

// objects_near_text is a host composition. Only the engine commands on
// which it depends should determine whether the user sees it in discovery.
func TestCatalogNearTextRequiresBothCommands(t *testing.T) {
	for _, tc := range []struct {
		name     string
		commands []engineCommand
		offered  bool
	}{
		{"both", []engineCommand{{ID: "texts"}, {ID: "entities"}}, true},
		{"texts only", []engineCommand{{ID: "texts"}}, false},
		{"entities only", []engineCommand{{ID: "entities"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := New(registryEngine{commands: tc.commands})
			doc := craftagent.Document{App: adapter.App(), Format: "dxf"}
			tools, err := adapter.EngineTools(t.Context(), doc)
			if err != nil {
				t.Fatal(err)
			}
			catalog := craftagent.BuildCatalog(craftagent.MustPolicy(doc.App), doc, adapter.Handoff(doc), tools, nil, false)
			found := false
			for _, tool := range catalog.Tools {
				if tool.Name != nearTextTool {
					continue
				}
				found = true
				if tool.Access != craftagent.AccessRead || tool.Description == "" || !json.Valid(tool.InputSchema) {
					t.Errorf("incomplete read tool: %+v", tool)
				}
			}
			if found != tc.offered {
				t.Fatalf("%s offered=%v, want %v", nearTextTool, found, tc.offered)
			}
		})
	}
}
