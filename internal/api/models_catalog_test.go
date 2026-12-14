package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/crewship-ai/crewship/config"
	"github.com/crewship-ai/crewship/internal/componentcatalog"
)

// The runtime model catalog is the validated document with its version: the
// same bytes the web bundle imports today, so phase 2 can switch the UI to it
// without a visible change.
func TestModelsCatalog_ServesTheValidatedCatalogWithItsVersion(t *testing.T) {
	h := &ModelsHandler{}
	rr := httptest.NewRecorder()
	h.Catalog(rr, httptest.NewRequest("GET", "/api/v1/models/catalog", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Version string          `json:"version"`
		Source  string          `json:"source"`
		Catalog json.RawMessage `json:"catalog"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Version == "" || body.Version != componentcatalog.Effective().ModelsVersion || body.Source != componentcatalog.SourceBaseline {
		t.Fatalf("version %q, source %q", body.Version, body.Source)
	}
	// writeJSON escapes HTML characters, so compare the decoded documents.
	var served, embedded any
	if err := json.Unmarshal(body.Catalog, &served); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(config.ModelsJSON, &embedded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(served, embedded) {
		t.Fatal("served catalog differs from config/models.json")
	}
}
