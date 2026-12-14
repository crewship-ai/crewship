package resourcelifecycle

import (
	"database/sql"
	"testing"
	"time"
)

// A restore keeps a soft-deleted crew's environments only when they exist;
// a live crew's current environment stays exact, also when a deleted crew
// names the same image.
func TestRestoredImageReferencesKeepDeletedCrewEnvironmentsOnlyIfPresent(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE crews(id TEXT, cached_image TEXT, last_selected_image TEXT, previous_image TEXT, runtime_image TEXT, devcontainer_config TEXT, deleted_at TEXT, services_json TEXT)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	deleted := now.Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := db.Exec(`INSERT INTO crews(id,cached_image,last_selected_image,devcontainer_config,deleted_at) VALUES
		('live','sha256:live','sha256:shared',NULL,NULL),
		('gone','sha256:gone','sha256:shared',NULL,?),
		('broken','sha256:broken',NULL,'{not json',?)`, deleted, deleted); err != nil {
		t.Fatal(err)
	}
	got, err := RestoredImageReferences(t.Context(), db, now, "live", "gone", "broken")
	if err != nil {
		t.Fatalf("a deleted crew's unreadable configuration refused the restore: %v", err)
	}
	byRef := map[string]ImageReference{}
	for _, r := range got {
		byRef[r.Ref] = r
	}
	if r := byRef["sha256:live"]; !r.Required || r.IfPresent {
		t.Fatalf("live current environment must stay exact: %+v", r)
	}
	for _, ref := range []string{"sha256:gone", "sha256:broken"} {
		if r, ok := byRef[ref]; !ok || r.Required || !r.IfPresent {
			t.Fatalf("deleted crew environment %s must be kept if present, not required: %+v (listed %t)", ref, r, ok)
		}
	}
	if r := byRef["sha256:shared"]; r.IfPresent {
		t.Fatalf("an image a live crew also names lost its live protection: %+v", r)
	}

	// Collection and startup keep their exact selections unchanged.
	all, err := SelectedImageReferencesAt(t.Context(), db, now, "live", "gone")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if r.IfPresent {
			t.Fatalf("selection outside restore marked if-present: %+v", r)
		}
		if r.Ref == "sha256:gone" && !r.Required {
			t.Fatalf("collection no longer holds a deleted crew's current environment: %+v", r)
		}
	}
	if _, err := SelectedImageReferencesAt(t.Context(), db, now, "broken"); err == nil {
		t.Fatal("unreadable configuration outside restore must stay incomplete evidence")
	}
}

// A live crew whose environment the restore did not land keeps its images
// only if present; a landed crew sharing an image keeps it exact.
func TestRestoredImageReferencesUnlandedLiveCrewIfPresent(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE crews(id TEXT, cached_image TEXT, last_selected_image TEXT, previous_image TEXT, runtime_image TEXT, devcontainer_config TEXT, deleted_at TEXT, services_json TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO crews(id,cached_image,last_selected_image) VALUES
		('forked','sha256:forked','sha256:shared'),
		('landed','sha256:landed','sha256:shared'),
		('broken-live','sha256:broken',NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE crews SET devcontainer_config='{not json' WHERE id='broken-live'`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	got, err := RestoredImageReferencesUnlanded(t.Context(), db, now, map[string]bool{"forked": true}, "forked", "landed")
	if err != nil {
		t.Fatal(err)
	}
	byRef := map[string]ImageReference{}
	for _, r := range got {
		byRef[r.Ref] = r
	}
	if r := byRef["sha256:forked"]; r.Required || !r.IfPresent {
		t.Fatalf("unlanded live environment must be kept only if present: %+v", r)
	}
	if r := byRef["sha256:landed"]; !r.Required || r.IfPresent {
		t.Fatalf("landed environment must stay exact: %+v", r)
	}
	if r := byRef["sha256:shared"]; r.IfPresent {
		t.Fatalf("an image a landed crew also names lost its protection: %+v", r)
	}
	if _, err := RestoredImageReferencesUnlanded(t.Context(), db, now, map[string]bool{"broken-live": true}, "broken-live"); err == nil {
		t.Fatal("a live crew's unreadable configuration must still refuse")
	}
}
