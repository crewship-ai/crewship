package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A crew that has never run has no shared folder. A delivery the link allows
// creates it, and the file lands under incoming/<sender slug>.
func TestCrewDelivery_TargetWithoutSharedFolder(t *testing.T) {
	h, db, _, tmpDir, fromCrew, toCrew := covMsgRig(t)
	if _, err := db.Exec(`UPDATE crews SET slug = 'research' WHERE id = ?`, fromCrew); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	h.WriteFile(rr, covMsgUpload(t, toCrew, fromCrew, "notes.txt", "hello", true))
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(tmpDir, "crews", toCrew, "shared", "incoming", "research", "notes.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("delivered file = %q, %v; want hello under incoming/research", got, err)
	}
}

// A slug that is not one safe path element falls back to the crew ID.
func TestCrewDelivery_IncomingFolderFallsBackToID(t *testing.T) {
	h, db, _, _, fromCrew, _ := covMsgRig(t)
	for _, slug := range []string{"..", ".hidden", "a/b"} {
		if _, err := db.Exec(`UPDATE crews SET slug = ? WHERE id = ?`, slug, fromCrew); err != nil {
			t.Fatal(err)
		}
		if got := h.incomingFolderName(t.Context(), fromCrew); got != fromCrew {
			t.Errorf("slug %q: folder = %q, want the crew ID", slug, got)
		}
	}
}

func deliveryRefusal(t *testing.T, h *CrewMessagingHandler, toCrew, fromCrew string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	h.WriteFile(rr, covMsgUpload(t, toCrew, fromCrew, "x.txt", "x", true))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return body["error"]
}

// The refusal says why: Work only, one-way link, or no link at all. It never
// creates the target's folder.
func TestCrewDelivery_RefusalNamesTheReason(t *testing.T) {
	h, db, _, tmpDir, fromCrew, toCrew := covMsgRig(t)

	if _, err := db.Exec(`UPDATE crew_connections SET forward_file_access = 'none' WHERE id = 'cm-conn'`); err != nil {
		t.Fatal(err)
	}
	if msg := deliveryRefusal(t, h, toCrew, fromCrew); !strings.Contains(msg, "The link from From to To allows work only") || !strings.Contains(msg, "Deliver files") {
		t.Errorf("work only refusal = %q", msg)
	}
	if _, err := db.Exec(`UPDATE crew_connections SET forward_file_access = 'read' WHERE id = 'cm-conn'`); err != nil {
		t.Fatal(err)
	}
	if msg := deliveryRefusal(t, h, toCrew, fromCrew); !strings.Contains(msg, "allows viewing files") {
		t.Errorf("view files refusal = %q", msg)
	}

	if _, err := db.Exec(`UPDATE crew_connections SET direction = 'unidirectional', forward_file_access = 'read_write' WHERE id = 'cm-conn'`); err != nil {
		t.Fatal(err)
	}
	if msg := deliveryRefusal(t, h, fromCrew, toCrew); !strings.Contains(msg, "one-way, from From to To") {
		t.Errorf("one-way refusal = %q", msg)
	}

	if _, err := db.Exec(`DELETE FROM crew_connections WHERE id = 'cm-conn'`); err != nil {
		t.Fatal(err)
	}
	if msg := deliveryRefusal(t, h, toCrew, fromCrew); !strings.Contains(msg, "From is not linked to To") {
		t.Errorf("no link refusal = %q", msg)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "crews", toCrew)); !os.IsNotExist(err) {
		t.Errorf("a refused delivery created the target's folder: %v", err)
	}
}
