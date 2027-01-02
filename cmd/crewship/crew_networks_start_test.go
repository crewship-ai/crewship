package main

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/crewnetworks"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
)

type settledRuntime struct {
	provider.ContainerProvider
	settled bool
}

func (s settledRuntime) CrewNetworksSettled() bool { return s.settled }

func TestCrewNetworksAcrossStarts(t *testing.T) {
	db := testutil.MigratedDB(t).DB
	start := func(set *bool, created, supported bool) *config.Config {
		t.Helper()
		cfg := config.Default()
		cfg.Container.CrewNetworkAll = set
		if err := chooseCrewNetworks(t.Context(), db, cfg, created); err != nil {
			t.Fatal(err)
		}
		if err := settleCrewNetworks(t.Context(), db, cfg, settledRuntime{settled: supported && cfg.Container.CrewNetworkAuto}); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if c := start(nil, false, true); c.Container.SeparateCrewNetworks() || c.Container.CrewNetworkAuto {
		t.Fatalf("an existing installation changed: %+v", c.Container)
	}
	if c := start(nil, true, false); c.Container.SeparateCrewNetworks() || !c.Container.CrewNetworkAuto {
		t.Fatalf("new installation without support: %+v", c.Container)
	}
	if c := start(new(false), false, true); c.Container.SeparateCrewNetworks() || c.Container.CrewNetworkAuto {
		t.Fatalf("switched off by the operator: %+v", c.Container)
	}
	if c := start(nil, false, true); !c.Container.SeparateCrewNetworks() {
		t.Fatalf("support was found, yet crews share a network: %+v", c.Container)
	}
	// Moved to a host that cannot do it: still required, no silent sharing.
	c := start(nil, false, false)
	if !c.Container.SeparateCrewNetworks() || c.Container.CrewNetworkAuto || c.Container.CrewNetworkSource != crewnetworks.SourceStored {
		t.Fatalf("a kept choice was dropped: %+v", c.Container)
	}
	if got := dockerProviderConfig(c, noopGate{}); !got.CrewNetworkAll || got.CrewNetworkAuto || got.CrewNetworkSource != crewnetworks.SourceStored {
		t.Errorf("the provider was not told: %+v", got)
	}
}

// Every provider is told, whichever one the configuration or detection picks.
func TestAppleIsToldAboutCrewNetworks(t *testing.T) {
	cfg := config.Default()
	cfg.Container.CrewNetworkAll, cfg.Container.CrewNetworkSource, cfg.Container.CrewNetworkCrews = new(true), "why", []string{"one"}
	if got := appleProviderConfig(cfg, nil); !got.CrewNetworkAll || got.CrewNetworkAuto || got.CrewNetworkSource != "why" || len(got.CrewNetworkCrews) != 1 {
		t.Errorf("%+v", got)
	}
	cfg.Container.CrewNetworkAll, cfg.Container.CrewNetworkAuto = nil, true
	if got := appleProviderConfig(cfg, nil); got.CrewNetworkAll || !got.CrewNetworkAuto {
		t.Errorf("%+v", got)
	}
}
