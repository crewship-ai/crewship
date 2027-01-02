package config

import (
	"os"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCrewNetworkAllConfig(t *testing.T) {
	if Default().Container.CrewNetworkAll != nil {
		t.Fatal("instance-wide network rollout must be opt-in")
	}
	t.Setenv("CREWSHIP_CREW_NETWORK_CREWS", "")
	if err := os.Unsetenv("CREWSHIP_CREW_NETWORK_CREWS"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, yamlValue, env string
		want                 bool
	}{
		{"existing installation switched off", "  crew_network_all: false", "", false},
		{"yaml opt-in", "  crew_network_all: true", "", true},
		{"env opt-in", "  crew_network_all: false", "true", true},
		{"env rollback", "  crew_network_all: true", "false", false},
		{"typo keeps yaml", "  crew_network_all: true", "invalid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_CREW_NETWORK_ALL", tc.env)
			cfg := Default()
			if err := yaml.Unmarshal([]byte("container:\n  crew_network_crews: [pilot]\n"+tc.yamlValue+"\n"), cfg); err != nil {
				t.Fatal(err)
			}
			applyEnvOverrides(cfg)
			if cfg.Container.CrewNetworkAll == nil || cfg.Container.SeparateCrewNetworks() != tc.want || !reflect.DeepEqual(cfg.Container.CrewNetworkCrews, []string{"pilot"}) {
				t.Fatalf("all=%v crews=%v, want all=%t and pilot preserved", cfg.Container.CrewNetworkAll, cfg.Container.CrewNetworkCrews, tc.want)
			}
		})
	}
}

// Not set is a third answer: a new installation may choose for itself, one
// that was switched off may not.
func TestCrewNetworkAllNotSet(t *testing.T) {
	for _, text := range []string{"  network: crewship-agents", "  crew_network_all:"} {
		for _, env := range []string{"", "invalid"} {
			t.Setenv("CREWSHIP_CREW_NETWORK_ALL", env)
			cfg := Default()
			if err := yaml.Unmarshal([]byte("container:\n"+text+"\n"), cfg); err != nil {
				t.Fatal(err)
			}
			applyEnvOverrides(cfg)
			if cfg.Container.CrewNetworkAll != nil || cfg.Container.SeparateCrewNetworks() {
				t.Errorf("yaml %q env %q: %v, want not set", text, env, *cfg.Container.CrewNetworkAll)
			}
		}
	}
}

func TestCrewNetworkEnv(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      bool
		crews    string
		pool     string
		want     []string
		wantPool string
	}{
		{"unset is off", false, "", "", nil, ""},
		{"list and pool", true, " ops, cm-mkt ,", "10.231.0.0/16", []string{"ops", "cm-mkt"}, "10.231.0.0/16"},
		{"empty clears", true, "", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_CREW_NETWORK_CREWS", tc.crews)
			t.Setenv("CREWSHIP_CREW_NETWORK_POOL", tc.pool)
			if !tc.set {
				if err := os.Unsetenv("CREWSHIP_CREW_NETWORK_CREWS"); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &Config{}
			applyEnvOverrides(cfg)
			if !reflect.DeepEqual(cfg.Container.CrewNetworkCrews, tc.want) || cfg.Container.CrewNetworkPool != tc.wantPool {
				t.Fatalf("crews=%#v pool=%q", cfg.Container.CrewNetworkCrews, cfg.Container.CrewNetworkPool)
			}
		})
	}
}
