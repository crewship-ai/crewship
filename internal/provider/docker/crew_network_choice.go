package docker

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
)

// settleAutoCrewNetworks turns an automatic choice (#2240) into a definite
// one, once, before any crew can start. The shared network is used only when
// this deployment is known beforehand not to support separate ones. Anything
// uncertain keeps separate networks required: a crew then fails to start with
// the reason instead of silently joining the others.
func (p *Provider) settleAutoCrewNetworks(ctx context.Context) {
	if !p.cfg.CrewNetworkAuto || p.cfg.CrewNetworkAll {
		return
	}
	p.cfg.CrewNetworkAll = true
	err := p.crewNetworksAvailable(ctx)
	// A pool the operator chose is a request for crew networks: a mistake in
	// it is reported, not answered with a shared network.
	if errors.Is(err, errCrewNetworkUnsupported) || (errors.Is(err, errCrewNetworkPool) && p.cfg.CrewNetworkPool == "") {
		p.cfg.CrewNetworkAll = false
		p.crewNetworkShared = err.Error()
		p.logger.Warn("crews share one network and can reach each other: this deployment cannot give each crew its own", "reason", err)
		return
	}
	if err != nil {
		p.logger.Error("could not check whether each crew can have its own network; crews that need one do not start until it works", "error", err)
		return
	}
	p.crewNetworkSettled = true
}

// CrewNetworksSettled reports whether an automatic choice was confirmed for
// separate networks, so the installation can keep it.
func (p *Provider) CrewNetworksSettled() bool { return p.crewNetworkSettled }

// crewNetworksAvailable checks, without creating anything, whether this
// deployment can run a network per crew.
func (p *Provider) crewNetworksAvailable(ctx context.Context) error {
	if err := p.crewNetworkTopologySupported(); err != nil {
		return err
	}
	nets, err := p.client.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return fmt.Errorf("crew network: list networks: %w", err)
	}
	var used []netip.Prefix
	for _, n := range nets.Items {
		for _, c := range n.IPAM.Config {
			if c.Subnet.IsValid() {
				used = append(used, c.Subnet)
			}
		}
	}
	_, err = p.usableCrewNetworkPool(used)
	return err
}

// CrewNetworkReport implements provider.CrewNetworkReporter.
func (p *Provider) CrewNetworkReport(ctx context.Context, crews []provider.CrewRef) (provider.CrewNetworkReport, error) {
	report := provider.CrewNetworkReport{All: p.cfg.CrewNetworkAll, Source: p.cfg.CrewNetworkSource, Unavailable: p.crewNetworkShared}
	if report.Unavailable == "" {
		err := p.crewNetworksAvailable(ctx)
		if err != nil && !errors.Is(err, errCrewNetworkUnsupported) && !errors.Is(err, errCrewNetworkPool) {
			return report, err
		}
		if err != nil {
			report.Unavailable = err.Error()
		}
	}
	listed, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return report, fmt.Errorf("list containers: %w", err)
	}
	for _, crew := range crews {
		state := provider.CrewNetworkState{Crew: crew, Wanted: p.crewNetworkWanted(crew.ID, crew.Slug)}
		var found crewAttachments
		for _, c := range listed.Items {
			if c.State != container.StateRunning {
				continue
			}
			if _, ok := matchCrewContainer(c.Labels, c.Names, crew.ID, p.CrewContainerName(crew.ID, crew.Slug)); !ok {
				continue
			}
			state.Running = true
			found.add(p, c.NetworkSettings, crew.ID)
		}
		if state.Running {
			state.Network = found.place()
		}
		report.Crews = append(report.Crews, state)
	}
	return report, nil
}

// crewAttachments is where a crew's running containers were found.
type crewAttachments struct{ own, shared, other bool }

func (a *crewAttachments) add(p *Provider, ns *container.NetworkSettingsSummary, crewID string) {
	shared := p.cfg.Network
	if shared == "" {
		shared = "bridge"
	}
	if ns == nil || len(ns.Networks) == 0 {
		a.other = true
		return
	}
	for name := range ns.Networks {
		switch name {
		case p.crewNetworkName(crewID):
			a.own = true
		case shared:
			a.shared = true
		default:
			a.other = true
		}
	}
}

func (a crewAttachments) place() provider.CrewNetworkPlace {
	switch {
	case a.own && a.shared:
		return provider.CrewNetworkMixed
	case a.shared:
		return provider.CrewNetworkShared
	case a.own && a.other:
		return provider.CrewNetworkOwnAndUnknown
	case a.own:
		return provider.CrewNetworkOwn
	default:
		return provider.CrewNetworkUnknown
	}
}
