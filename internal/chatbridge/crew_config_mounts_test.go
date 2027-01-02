package chatbridge

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// The chat path carries read-only and the configured origin, and leaves the
// mounts known, so the provider compares them with an existing container.
func TestCrewRuntimeConfig_MountsReadOnlyAndResolved(t *testing.T) {
	info := &ChatInfo{
		CrewID:             "crew-a",
		CachedRequirements: devcontainer.MergeConfigSecurity(nil, `{"image":"x","mounts":[{"source":"c-${devcontainerId}","target":"/mnt/c","type":"volume","readonly":true}]}`),
	}
	cfg, err := info.CrewRuntimeConfig(1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MountsUnknown {
		t.Fatal("chat config marks its mounts unknown")
	}
	if len(cfg.ExtraMounts) != 1 || !cfg.ExtraMounts[0].ReadOnly || !cfg.ExtraMounts[0].Configured || cfg.ExtraMounts[0].Source != devcontainer.ExpandVars("c-${devcontainerId}", "crew-a") {
		t.Fatalf("mounts = %+v", cfg.ExtraMounts)
	}

	empty := &ChatInfo{CrewID: "crew-a"}
	cfg, err = empty.CrewRuntimeConfig(1024, 1)
	if err != nil || cfg.MountsUnknown || len(cfg.ExtraMounts) != 0 {
		t.Fatalf("config without mounts = %+v, %v; want known and empty", cfg, err)
	}
}
