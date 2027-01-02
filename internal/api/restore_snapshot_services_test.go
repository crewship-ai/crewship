package api

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/servicelifecycle"
	"github.com/crewship-ai/crewship/internal/testutil"
)

type startedServices []string

func (s *startedServices) EnsureCrewServices(_ context.Context, cfg provider.CrewConfig) (map[string]string, error) {
	for _, service := range cfg.Services {
		*s = append(*s, service.Name)
	}
	return nil, nil
}

func (s *startedServices) StopCrewService(context.Context, string, string, string) error { return nil }

// The controller ignores the holds, and an agent starts every service that
// nobody manages. Neither may start what a person stopped or removed after the
// snapshot, also not when all holds are gone.
func TestRestoredSnapshotStartsNoStoppedService(t *testing.T) {
	db := testutil.MigratedDB(t)
	path := db.Path()
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w1','Team','team');
		INSERT INTO crews(id,workspace_id,name,slug,services_json) VALUES('c1','w1','Crew','crew',
			'[{"name":"managed","image":"i"},{"name":"asked-later","image":"i"},{"name":"removed","image":"i"},{"name":"changed","image":"i"},{"name":"kept","image":"i"},{"name":"on-demand","image":"i"}]');
		INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,updated_at) VALUES('i1','c1','managed','running','2026-12-01'),('i2','c1','kept','running','2026-12-01')`)
	snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
	mustExec(t, db.DB, `VACUUM INTO '`+strings.ReplaceAll(snapshot, "'", "''")+`'`)
	mustExec(t, db.DB, `UPDATE service_runtime_intents SET desired_state='stopped',version=2 WHERE id='i1';
		INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,updated_at) VALUES('i3','c1','asked-later','stopped','2026-12-20');
		UPDATE crews SET services_json='[{"name":"managed","image":"i"},{"name":"asked-later","image":"i"},{"name":"changed","image":"i2"},{"name":"kept","image":"i"},{"name":"on-demand","image":"i"}]';
		INSERT INTO instance_holds(key,reason) VALUES('all','by hand')`)
	require.NoError(t, db.Close())
	_, err := database.RestoreSnapshotReport(path, snapshot)
	require.NoError(t, err)
	restored, err := database.Open("file:" + path)
	require.NoError(t, err)
	defer restored.Close()

	started := &startedServices{}
	controller := &servicelifecycle.Controller{DB: restored.DB, Runtime: started, Resolve: func(ctx context.Context, crew, ws, name string) (provider.CrewConfig, error) {
		return ResolveManagedService(ctx, restored.DB, crew, ws, name)
	}}
	check := func(when string) {
		*started = nil
		mustExec(t, restored.DB, `UPDATE service_runtime_intents SET next_attempt_at=''`)
		controller.Reconcile(t.Context())
		require.Equal(t, []string{"kept"}, []string(*started), when+": started by the controller")
		cfg := provider.CrewConfig{ID: "c1"}
		for _, name := range []string{"managed", "asked-later", "removed", "changed", "kept", "on-demand"} {
			cfg.Services = append(cfg.Services, provider.CrewService{Name: name})
		}
		cfg, err := servicelifecycle.FilterServices(t.Context(), restored.DB, cfg)
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(cfg.Services, func(s provider.CrewService) bool { return s.Name == "on-demand" }))
		require.Len(t, cfg.Services, 1, when+": started with an agent")
	}
	check("on hold")
	holds := quiesce.NewHolds()
	require.NoError(t, holds.Load(t.Context(), restored.DB))
	require.True(t, holds.Held("queue"))
	_, err = holds.Resume(t.Context(), restored.DB, "all")
	require.NoError(t, err)
	require.Equal(t, sql.NullString{}, func() (key sql.NullString) {
		require.NoError(t, restored.QueryRow(`SELECT max(key) FROM instance_holds`).Scan(&key))
		return key
	}())
	check("after resume all")
}
