package server

import (
	"context"
	"database/sql"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

func managedLaunchResolver(db *sql.DB) orchestrator.ManagedLaunchResolver {
	return managedLaunchResolverFor(db, false)
}

// The outer-isolation opt-in qualifies the selected Codex, without banning
// other adapters from the crew or weakening the existing static pilot.
func managedLaunchResolverFor(db *sql.DB, mixed bool) orchestrator.ManagedLaunchResolver {
	return func(ctx context.Context, workspace, crew, adapter string) (*managedlaunch.Descriptor, error) {
		return api.ResolveManagedLaunch(ctx, db, workspace, crew, adapter, mixed)
	}
}
