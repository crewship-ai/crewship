package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

const crewVolumesPrunePath = "/api/v1/admin/instance/crew-volumes/prune"

type pruneTestRuntime struct {
	volumes map[string]resourcelifecycle.CrewVolume
}

func (f *pruneTestRuntime) List(context.Context) ([]resourcelifecycle.Container, error) {
	return nil, nil
}
func (f *pruneTestRuntime) Inspect(context.Context, string) (resourcelifecycle.Container, error) {
	return resourcelifecycle.Container{}, resourcelifecycle.ErrNotFound
}
func (f *pruneTestRuntime) Stop(context.Context, string) error   { return nil }
func (f *pruneTestRuntime) Remove(context.Context, string) error { return nil }
func (f *pruneTestRuntime) Close() error                         { return nil }
func (f *pruneTestRuntime) ListCrewVolumes(context.Context, string) ([]resourcelifecycle.CrewVolume, error) {
	out := []resourcelifecycle.CrewVolume{}
	for _, v := range f.volumes {
		out = append(out, v)
	}
	return out, nil
}
func (f *pruneTestRuntime) RemoveCrewVolume(_ context.Context, v resourcelifecycle.CrewVolume) error {
	if _, ok := f.volumes[v.Name]; !ok {
		return resourcelifecycle.ErrNotFound
	}
	delete(f.volumes, v.Name)
	return nil
}

func TestCrewVolumesPruneAdmin(t *testing.T) {
	f := newInstanceFixture(t)
	// No container runtime with crew volumes: say so, rather than succeed.
	wantCode(t, f.do(f.boss, "POST", crewVolumesPrunePath, `{"orphaned":true,"dry_run":true}`), http.StatusServiceUnavailable, "no cleanup controller")

	rt := &pruneTestRuntime{volumes: map[string]resourcelifecycle.CrewVolume{
		"crewship-home-ops-cmgone000000000000000001": {Name: "crewship-home-ops-cmgone000000000000000001", CrewID: "cmgone000000000000000001", Kind: resourcelifecycle.CrewHomeVolumeKind, Labelled: true, InstanceID: "installation-a", CreatedAt: "2026-12-03T08:00:00Z"},
	}}
	f.r.containerCleanup = &resourcelifecycle.Controller{DB: f.db, InstanceID: "installation-a", Connect: func(context.Context) (resourcelifecycle.Runtime, error) { return rt, nil }}

	wantCode(t, f.do(f.wsAdmin, "POST", crewVolumesPrunePath, `{"orphaned":true}`), http.StatusForbidden, "workspace admin")
	wantCode(t, f.do(f.boss, "POST", crewVolumesPrunePath, `{"dry_run":true}`), http.StatusBadRequest, "without orphaned")
	wantCode(t, f.do(f.boss, "POST", crewVolumesPrunePath, `{"orphaned":true,"everything":true}`), http.StatusBadRequest, "unknown field")

	rr := f.do(f.boss, "POST", crewVolumesPrunePath, `{"orphaned":true,"dry_run":true}`)
	wantCode(t, rr, http.StatusOK, "dry run")
	res := decodeAs[resourcelifecycle.CrewVolumePruneResult](t, rr.Body.Bytes())
	if !res.DryRun || len(res.Items) != 1 || res.Items[0].Action != "would_remove" || len(rt.volumes) != 1 {
		t.Fatalf("dry run %+v, volumes %v", res, rt.volumes)
	}

	wantCode(t, f.do(f.boss, "POST", crewVolumesPrunePath, `{"orphaned":true}`), http.StatusBadRequest, "without targets")
	validDelete := `{"orphaned":true,"targets":[{"name":"crewship-home-ops-cmgone000000000000000001","created_at":"2026-12-03T08:00:00Z"}]}`
	oversized := validDelete + strings.Repeat(" ", resourcelifecycle.CrewVolumePruneRequestMaxBytes)
	wantCode(t, f.do(f.boss, "POST", crewVolumesPrunePath, oversized), http.StatusBadRequest, "over the body limit")
	if len(rt.volumes) != 1 {
		t.Fatal("oversized request removed the target")
	}
	rr = f.do(f.boss, "POST", crewVolumesPrunePath, validDelete)
	wantCode(t, rr, http.StatusOK, "prune")
	res = decodeAs[resourcelifecycle.CrewVolumePruneResult](t, rr.Body.Bytes())
	if res.DryRun || len(res.Items) != 1 || res.Items[0].Action != "removed" || len(rt.volumes) != 0 {
		t.Fatalf("prune %+v, volumes %v", res, rt.volumes)
	}
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM instance_audit_logs WHERE action='instance.crew_volumes_pruned'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit rows %d %v", n, err)
	}
}
