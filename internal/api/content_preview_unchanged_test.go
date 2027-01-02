package api

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func (rig contentPreviewRig) ask(ctx context.Context, tag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@native-page/preview", nil).WithContext(ctx)
	r.SetPathValue("slug", "@native-page")
	if tag != "" {
		r.Header.Set("If-None-Match", tag)
	}
	w := httptest.NewRecorder()
	rig.d.contentPreview(w, r)
	return w
}

// Who still holds the preview gets a confirmation without content, but only
// after all the checks, and any change they would see sends it again.
func TestPreviewConfirmsWhatDidNotChange(t *testing.T) {
	rig := newBlocksRig(t)
	reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "read")
	tag := ""
	changed := func(what string) {
		t.Helper()
		w := rig.ask(reader, tag)
		next := w.Header().Get("ETag")
		if w.Code != 200 || w.Body.Len() == 0 || next == "" || next == tag {
			t.Fatalf("%s: %d, %d bytes, tag %q after %q", what, w.Code, w.Body.Len(), next, tag)
		}
		tag = next
	}
	same := func(what string) {
		t.Helper()
		for _, held := range []string{tag, "W/" + tag} {
			if w := rig.ask(reader, held); w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatalf("%s: %d, %d bytes", what, w.Code, w.Body.Len())
			}
		}
	}
	changed("first")
	same("nothing happened")
	// Rows change without a new version.
	mustExec(t, rig.db, `UPDATE artifact_data_documents SET version=2,value_json='{"name":"Plaster","note":"n"}' WHERE page_id='native-page' AND collection='jobs'`)
	changed("a row")
	rig.addRow(t, "jobs", "two", `{"name":"Floor"}`)
	changed("a new row")
	mustExec(t, rig.db, `DELETE FROM artifact_data_documents WHERE page_id='native-page' AND collection='jobs' AND id='two'`)
	changed("a row less")
	rig.addRow(t, "costs", "two", `{"price":1}`)
	same("a row of another screen")
	if w := rig.ask(rig.owner, tag); w.Code != 200 {
		t.Errorf("the owner's newer version: %d", w.Code)
	}
	mustExec(t, rig.db, `UPDATE artifact_version_heads SET shared_version=4 WHERE page_id='native-page'`)
	changed("another shared version")
	same("again")

	mustExec(t, rig.db, `DELETE FROM page_grants WHERE page_id='native-page'`)
	if w := rig.ask(reader, tag); w.Code != 404 || w.Header().Get("ETag") != "" {
		t.Errorf("a reader without access, who holds the preview: %d", w.Code)
	}
}

func TestSheetPreviewConfirmsWhatDidNotChange(t *testing.T) {
	rig := newContentPreviewRig(t)
	if w := rig.ask(rig.owner, ""); w.Code != 200 || w.Header().Get("ETag") != "" {
		t.Fatalf("pending: %d, tag %q", w.Code, w.Header().Get("ETag"))
	}
	rig.work(t)
	w := rig.ask(rig.owner, "")
	tag := w.Header().Get("ETag")
	if w.Code != 200 || tag == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w = rig.ask(rig.owner, tag); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Errorf("%d, %d bytes", w.Code, w.Body.Len())
	}
}

// connectionsAt notes how many connections are taken when a message is logged.
type connectionsAt struct {
	slog.Handler
	db   *sql.DB
	seen *[]int
}

func (connectionsAt) Enabled(context.Context, slog.Level) bool { return true }

func (c connectionsAt) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "preview image missing from storage" {
		*c.seen = append(*c.seen, c.db.Stats().InUse)
	}
	return nil
}

// A picture is read without a database connection. A lost one is told in the
// log at the moment of reading, which is where this looks. An answer without
// it carries no tag, so the picture appears once it is back.
func TestPreviewReadsPicturesAfterTheTransaction(t *testing.T) {
	rig := newBlocksRig(t)
	var seen []int
	rig.d.human.pages.logger = slog.New(connectionsAt{slog.DiscardHandler, rig.db, &seen})
	whole := rig.ask(rig.owner, "").Header().Get("ETag")
	if whole == "" || len(seen) != 0 {
		t.Fatalf("tag %q, %v", whole, seen)
	}
	storage := rig.d.human.pages.storagePath
	if err := os.Rename(storage, storage+"-away"); err != nil {
		t.Fatal(err)
	}
	// Confirming reads no file at all.
	if w := rig.ask(rig.owner, whole); w.Code != http.StatusNotModified || len(seen) != 0 {
		t.Errorf("confirming: %d, %v", w.Code, seen)
	}
	if w := rig.ask(rig.owner, ""); w.Code != 200 || w.Header().Get("ETag") != "" {
		t.Errorf("without its picture: %d, tag %q", w.Code, w.Header().Get("ETag"))
	}
	if len(seen) != 1 || seen[0] != 0 {
		t.Errorf("connections taken while a picture was read: %v", seen)
	}
}
