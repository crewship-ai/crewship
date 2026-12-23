package api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestDocumentAvailabilityNativeSheetRequiresItsOwnLiveQualifiedProfile(t *testing.T) {
	for _, mode := range []string{"off", "unqualified", "word-only", "grid-only", "both"} {
		t.Run(mode, func(t *testing.T) {
			human := &craftNativeHTTP{enabled: mode != "off"}
			documents := newCraftNativeDocumentsHTTP(human, nil)
			if mode == "word-only" || mode == "both" {
				documents.applications["wordcraft"] = craftNativeApplication{}
			}
			if mode == "grid-only" || mode == "both" || mode == "off" {
				documents.applications["gridcraft"] = craftNativeApplication{}
			}
			router := &Router{pages: &PageHandler{}, craftNativeHTTP: human, craftNativeDocuments: documents}
			raw, err := json.Marshal(router.documentAvailability(httptest.NewRequest("GET", "/api/v1/documents/status", nil)))
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["gridcraft_native"] != (mode == "grid-only" || mode == "both") {
				t.Fatalf("Sheet capability mode %s: %s", mode, raw)
			}
			if fields["wordcraft_native"] != (mode == "word-only" || mode == "both") {
				t.Fatalf("Word capability mode %s: %s", mode, raw)
			}
			if fields["enabled"] != false {
				t.Fatal("native capability enabled unrelated legacy Docs")
			}
		})
	}
}

func TestNativeSheetPageMetadataKeepsExplicitApplicationOnReopen(t *testing.T) {
	f, manager, ctx := craftNativeHTTPFixture(t)
	f.seedPage(t, "native-sheet", "native-sheet", "Native Sheet", f.userID, "")
	mustExec(t, f.db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) SELECT 'native-sheet',workspace_id,'gridcraft',engine_revision,engine_sha256,editor_bundle FROM craft_native_documents WHERE page_id='native-page'`)
	for _, operation := range []string{"get", "list"} {
		t.Run(operation, func(t *testing.T) {
			request := httptest.NewRequest("GET", "/api/v1/pages/native-sheet", nil).WithContext(ctx)
			request.SetPathValue("slug", "native-sheet")
			out := httptest.NewRecorder()
			if operation == "get" {
				manager.pages.Get(out, request)
			} else {
				manager.pages.List(out, request)
			}
			if out.Code != 200 {
				t.Fatalf("metadata status %d", out.Code)
			}
			var row map[string]any
			if operation == "get" {
				if err := json.Unmarshal(out.Body.Bytes(), &row); err != nil {
					t.Fatal(err)
				}
			} else {
				var rows []map[string]any
				if err := json.Unmarshal(out.Body.Bytes(), &rows); err != nil {
					t.Fatal(err)
				}
				for _, candidate := range rows {
					if candidate["id"] == "native-sheet" {
						row = candidate
					}
				}
			}
			if row["native_craft_application"] != "gridcraft" {
				t.Fatalf("Sheet reopen descriptor missing: %s", out.Body.String())
			}
		})
	}
}

// gridcraft_workbook says a Sheet is kept as its file: only with a workbook profile, and only
// while a Sheet may be created at all.
func TestDocumentAvailabilitySaysWhenASheetIsItsWorkbookFile(t *testing.T) {
	for _, mode := range []string{"native", "workbook", "workbook-off"} {
		human := &craftNativeHTTP{enabled: mode != "workbook-off"}
		documents := newCraftNativeDocumentsHTTP(human, nil)
		app := craftNativeApplication{}
		if mode != "native" {
			app.Store.Format = mooring.NativeFormatWorkbook
		}
		documents.applications["gridcraft"] = app
		router := &Router{pages: &PageHandler{}, craftNativeHTTP: human, craftNativeDocuments: documents}
		raw, _ := json.Marshal(router.documentAvailability(httptest.NewRequest("GET", "/api/v1/documents/status", nil)))
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if got, _ := fields["gridcraft_workbook"].(bool); got != (mode == "workbook") {
			t.Errorf("%s: %s", mode, raw)
		}
	}
}

// The library downloads an editor ahead only where a document can be opened.
func TestDocumentAvailabilityNamesTheEditorCodeOfRunningApplications(t *testing.T) {
	human := &craftNativeHTTP{enabled: true}
	documents := newCraftNativeDocumentsHTTP(human, nil)
	documents.applications["wordcraft"] = craftNativeApplication{EditorCode: "/_editor/b/x/word.wasm"}
	documents.applications["gridcraft"] = craftNativeApplication{}
	router := &Router{pages: &PageHandler{}, craftNativeHTTP: human, craftNativeDocuments: documents}
	got := router.documentAvailability(httptest.NewRequest("GET", "/api/v1/documents/status", nil)).EditorCode
	if len(got) != 1 || got["wordcraft"] != "/_editor/b/x/word.wasm" {
		t.Fatalf("editor code %v", got)
	}
}

// A file application that cannot make a file still reports its mode, so people
// can be told whether it is turned off or not ready.
func TestDocumentAvailabilityReportsTheModeOfFileApplications(t *testing.T) {
	human := &craftNativeHTTP{enabled: true}
	router := &Router{pages: &PageHandler{}, craftNativeHTTP: human, craftNativeDocuments: newCraftNativeDocumentsHTTP(human, nil)}
	status := router.documentAvailability(httptest.NewRequest("GET", "/api/v1/documents/status", nil))
	for _, app := range []string{"pdfcraft", "cadcraft", "figcraft"} {
		if status.CraftFiles[app] || status.Applications[app] != craftapps.ModeOpen {
			t.Errorf("%s: creatable %v, mode %q; want false, open", app, status.CraftFiles[app], status.Applications[app])
		}
	}
}
