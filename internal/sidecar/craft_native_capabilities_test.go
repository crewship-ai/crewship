package sidecar

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
)

// Every command the crewship-craft tool schema offers a confirmed native task
// is declared by the Word or Sheet guide header, and nothing more is.
func TestNativeCraftSchemaCommandsAreTheDeclaredCapabilities(t *testing.T) {
	var schema struct {
		Properties struct {
			Commands struct {
				Items struct {
					Properties struct {
						Command struct {
							Enum []string `json:"enum"`
						} `json:"command"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"commands"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(nativeCraftToolSchema("apply"), &schema); err != nil {
		t.Fatal(err)
	}
	offered := schema.Properties.Commands.Items.Properties.Command.Enum
	var declared []string
	for _, kind := range []string{"word", "sheet"} {
		guide, err := kindguide.Lookup(kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, capability := range guide.Capabilities.Supported {
			_, name, ok := strings.Cut(capability, ".")
			if !ok || capability == "proposal" {
				continue
			}
			command := name
			for i, r := range name {
				if r >= 'A' && r <= 'Z' {
					command = name[:i] + "." + strings.ToLower(string(r)) + name[i+1:]
					break
				}
			}
			declared = append(declared, command)
		}
	}
	slices.Sort(offered)
	slices.Sort(declared)
	if !slices.Equal(offered, declared) {
		t.Fatalf("native tool schema offers %v, guides declare %v", offered, declared)
	}
}
