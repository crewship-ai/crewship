package sidecar

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
)

// Every command the crewship-craft tool schema offers a confirmed native task
// is declared as a task command by the Word or Sheet guide, and nothing more is.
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
		for _, capability := range kindguide.TaskCommands(kind) {
			_, name, ok := strings.Cut(capability, ".")
			if !ok {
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
