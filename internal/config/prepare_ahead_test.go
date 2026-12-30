package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareCrewsAhead_OnByDefaultAndSwitchable(t *testing.T) {
	if !Default().Container.PrepareCrewsAhead {
		t.Fatal("crews are not prepared ahead by default")
	}
	path := filepath.Join(t.TempDir(), "crewship.yml")
	if err := os.WriteFile(path, []byte("container:\n  prepare_crews_ahead: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Container.PrepareCrewsAhead {
		t.Fatal("the configuration file did not switch preparation off")
	}
	t.Setenv("CREWSHIP_PREPARE_CREWS_AHEAD", "true")
	if cfg, err = Load(path); err != nil || !cfg.Container.PrepareCrewsAhead {
		t.Fatalf("the environment did not override the file: %v", err)
	}
	t.Setenv("CREWSHIP_PREPARE_CREWS_AHEAD", "false")
	if cfg, err = Load(""); err != nil || cfg.Container.PrepareCrewsAhead {
		t.Fatalf("the environment did not switch preparation off: %v", err)
	}
}
