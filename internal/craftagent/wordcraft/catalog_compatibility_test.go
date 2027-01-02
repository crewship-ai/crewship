package wordcraft

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// A compatible engine may provide the primary command but lack a supporting
// command. Discovery must withhold the entire plan for that engine.
func TestCatalogRequiresEveryWordPlanCommand(t *testing.T) {
	policy := craftagent.MustPolicy(App)
	complete := map[string]string{}
	for _, spec := range tools {
		for _, id := range spec.commands() {
			complete[id] = ""
		}
	}
	for _, pt := range policy.Tools {
		spec := tools[pt.Name]
		t.Run(pt.Name, func(t *testing.T) {
			for _, missing := range append([]string{""}, spec.commands()...) {
				id := missing
				if id == "" {
					id = "complete"
				}
				t.Run(id, func(t *testing.T) {
					registry := map[string]string{}
					for command, params := range complete {
						if command != missing {
							registry[command] = params
						}
					}
					engine := execEngine{sha: "test"}
					adapter := Adapter{
						Engine:   func(context.Context, craftagent.Document) (craftengine.Engine, error) { return engine, nil },
						registry: map[string]map[string]string{engine.SHA256(): registry},
					}
					offered, err := adapter.EngineTools(t.Context(), craftagent.Document{App: App, Format: "docx"})
					if err != nil {
						t.Fatal(err)
					}
					index := slices.IndexFunc(offered, func(tool craftagent.EngineTool) bool { return tool.Name == pt.EngineName() })
					if missing != "" {
						if index >= 0 {
							t.Fatalf("offered %s without %s", pt.Name, missing)
						}
						return
					}
					if index < 0 {
						t.Fatalf("missing %s from complete command registry", pt.Name)
					}
					var schema struct {
						Type                 string
						Properties           map[string]json.RawMessage
						Required             []string
						AdditionalProperties *bool
					}
					if err := json.Unmarshal(offered[index].InputSchema, &schema); err != nil {
						t.Fatal(err)
					}
					if schema.Type != "object" || len(schema.Properties) == 0 || schema.AdditionalProperties == nil || *schema.AdditionalProperties {
						t.Fatalf("expected a closed object schema for %s", pt.Name)
					}
					for _, name := range schema.Required {
						if _, ok := schema.Properties[name]; !ok {
							t.Errorf("required field %q absent from properties", name)
						}
					}
				})
			}
		})
	}
}
