package main

import (
	"context"
	"database/sql"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/crewnetworks"
	"github.com/crewship-ai/crewship/internal/provider"
)

// chooseCrewNetworks puts the choice for this start into cfg: the operator's
// own value, else the one recorded when the database was created.
// newInstallation is BeginInstallation's answer from before the migrations.
func chooseCrewNetworks(ctx context.Context, db *sql.DB, cfg *config.Config, newInstallation bool) error {
	if newInstallation {
		if err := crewnetworks.CompleteInstallation(ctx, db); err != nil {
			return err
		}
	}
	recorded, err := crewnetworks.Recorded(ctx, db)
	if err != nil {
		return err
	}
	choice := crewnetworks.Resolve(cfg.Container.CrewNetworkAll, recorded)
	cfg.Container.CrewNetworkAuto, cfg.Container.CrewNetworkSource = choice.Auto, choice.Source
	if choice.All {
		cfg.Container.CrewNetworkAll = &choice.All
	}
	return nil
}

// settleCrewNetworks keeps an automatic choice for good once the provider has
// confirmed it, so a later change of the host cannot put crews back together.
func settleCrewNetworks(ctx context.Context, db *sql.DB, cfg *config.Config, ctr provider.ContainerProvider) error {
	if s, ok := ctr.(interface{ CrewNetworksSettled() bool }); ok && cfg.Container.CrewNetworkAuto && s.CrewNetworksSettled() {
		separate := true
		cfg.Container.CrewNetworkAll, cfg.Container.CrewNetworkAuto = &separate, false
		return crewnetworks.Settle(ctx, db)
	}
	return nil
}
