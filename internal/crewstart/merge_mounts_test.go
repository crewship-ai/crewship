package crewstart

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// A chat config with no mounts and a completed config agree that the crew's
// mounts were resolved, so reuse compares them with the container.
func TestMergeConfig_MountsResolved(t *testing.T) {
	ro := []provider.CrewMount{{Source: "c-0123456789abcdef", Target: "/mnt/c", ReadOnly: true}}
	if got := mergeConfig(provider.CrewConfig{ID: "c"}, provider.CrewConfig{MountsResolved: true, ExtraMounts: ro}); !got.MountsResolved || len(got.ExtraMounts) != 1 || !got.ExtraMounts[0].ReadOnly {
		t.Fatalf("merged = %+v", got)
	}
	if got := mergeConfig(provider.CrewConfig{ID: "c", MountsResolved: true}, provider.CrewConfig{}); !got.MountsResolved {
		t.Fatal("base resolution lost")
	}
	if got := mergeConfig(provider.CrewConfig{ID: "c"}, provider.CrewConfig{}); got.MountsResolved {
		t.Fatal("unresolved configs merged as resolved")
	}
}
