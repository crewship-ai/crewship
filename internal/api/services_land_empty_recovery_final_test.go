package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A recovered instance whose bundle staged no service data previews landing
// as an empty, successful result; landing itself says there is nothing to do.
func TestServiceLanding_NothingStaged(t *testing.T) {
	f := newInstanceFixture(t)
	probe := &apiServiceSnapshotProbe{}
	f.r.instanceBackups.SetRecovery(InstanceRecoveryConfig{DataDir: t.TempDir(), ServiceSnapshots: probe})
	route := "/api/v1/admin/instance/backups/services/land"
	rr := f.do(f.boss, "POST", route, `{"dry_run":true}`)
	wantCode(t, rr, http.StatusOK, "preview with nothing staged")
	var out landServicesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || out.Images != 0 || !out.DryRun {
		t.Fatalf("preview body: %+v %v (%s)", out, err, rr.Body.String())
	}
	wantCode(t, f.do(f.boss, "POST", route, `{}`), http.StatusConflict, "landing with nothing staged")
	if probe.imports != 0 {
		t.Fatal("nothing staged, yet an image was imported")
	}
}

// A pending plan that does not verify is not "nothing staged".
func TestServiceLanding_UnverifiablePendingPlanStaysAnError(t *testing.T) {
	f := newInstanceFixture(t)
	dir := t.TempDir()
	staging := filepath.Join(dir, backup.RecoveredServicesDir)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, ".landing-broken.json"), []byte(`{"items":[{"bogus":1}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.r.instanceBackups.SetRecovery(InstanceRecoveryConfig{DataDir: dir, ServiceSnapshots: &apiServiceSnapshotProbe{}})
	rr := f.do(f.boss, "POST", "/api/v1/admin/instance/backups/services/land", `{"dry_run":true}`)
	if rr.Code == http.StatusOK {
		t.Fatalf("unverifiable pending plan previewed as fine: %s", rr.Body.String())
	}
}
