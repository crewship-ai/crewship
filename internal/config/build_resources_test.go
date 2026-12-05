package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildResources_OptInAndEnvironmentOverride(t *testing.T) {
	if limits := Default().Container.Build; limits != (ProvisioningResources{}) {
		t.Fatalf("existing installations get unexpected new resource limits: %+v", limits)
	}

	path := filepath.Join(t.TempDir(), "crewship.yml")
	if err := os.WriteFile(path, []byte(`container:
  build:
    max_concurrent: 1
    scratch_memory_mb: 2048
    scratch_cpus: 1.5
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWSHIP_BUILD_MAX_CONCURRENT", "2")
	t.Setenv("CREWSHIP_BUILD_SCRATCH_MEMORY_MB", "3072")
	t.Setenv("CREWSHIP_BUILD_SCRATCH_CPUS", "2.5")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := ProvisioningResources{MaxConcurrent: 2, ScratchMemoryMB: 3072, ScratchCPUs: 2.5}
	if got := cfg.Container.Build; got != want {
		t.Fatalf("build resources = %+v, want %+v", got, want)
	}
	t.Setenv("CREWSHIP_BUILD_SCRATCH_CPUS", "NaN")
	if _, err := Load(path); err == nil {
		t.Fatal("expected invalid scratch CPU quota to be refused")
	}
}
