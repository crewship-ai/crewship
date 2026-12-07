package resourcelifecycle

import (
	"database/sql"
	"testing"
	"time"
)

func TestSelectedImageReferencesRetainingDropsDeletedCrews(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE crews(id TEXT, cached_image TEXT, last_selected_image TEXT, previous_image TEXT, runtime_image TEXT, devcontainer_config TEXT, deleted_at TEXT, services_json TEXT)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO crews(id,cached_image,deleted_at) VALUES('live','sha256:live',NULL),('gone','sha256:gone',?)`, now.Add(-time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	refs := func(retention time.Duration) map[string]bool {
		got, err := SelectedImageReferencesRetaining(t.Context(), db, now, retention)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, r := range got {
			out[r.Ref] = true
		}
		return out
	}
	if got := refs(DeletedCrewImageRetention); !got["sha256:live"] || !got["sha256:gone"] {
		t.Fatalf("with retention: %v", got)
	}
	if got := refs(0); !got["sha256:live"] || got["sha256:gone"] {
		t.Fatalf("without retention: %v", got)
	}
}
