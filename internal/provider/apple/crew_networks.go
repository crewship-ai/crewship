package apple

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/crewship-ai/crewship/internal/provider"
)

// noCrewNetworks is why a crew that must have its own network is refused.
const noCrewNetworks = "the Apple container provider runs every crew on one network"

func (p *Provider) crewNetworkWanted(id, slug string) bool {
	return p.cfg.CrewNetworkAll || slices.Contains(p.cfg.CrewNetworkCrews, id) || slices.Contains(p.cfg.CrewNetworkCrews, slug)
}

// CrewNetworkReport implements provider.CrewNetworkReporter.
func (p *Provider) CrewNetworkReport(ctx context.Context, crews []provider.CrewRef) (provider.CrewNetworkReport, error) {
	report := provider.CrewNetworkReport{All: p.cfg.CrewNetworkAll, Source: p.cfg.CrewNetworkSource, Unavailable: noCrewNetworks}
	out, err := runCLI(ctx, "list", "--all", "--format", "json")
	if err != nil {
		return report, fmt.Errorf("list containers: %w", err)
	}
	var containers []containerListEntry
	if err := json.Unmarshal(out, &containers); err != nil {
		return report, fmt.Errorf("list containers: %w", err)
	}
	running := map[string]bool{}
	for _, c := range containers {
		running[c.Configuration.ID] = c.State() == "running"
	}
	for _, crew := range crews {
		s := provider.CrewNetworkState{Crew: crew, Wanted: p.crewNetworkWanted(crew.ID, crew.Slug), Running: running[p.CrewContainerName(crew.ID, crew.Slug)]}
		if s.Running {
			s.Network = provider.CrewNetworkShared
		}
		report.Crews = append(report.Crews, s)
	}
	return report, nil
}
