package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	var served, embedded bytes.Buffer
	if err := json.Compact(&served, body.Catalog); err != nil {
		t.Fatal(err)
	}
	if err := json.Compact(&embedded, config.ModelsJSON); err != nil {
		t.Fatal(err)
	}
	if served.String() != embedded.String() {
		t.Fatal("served catalog differs from config/models.json")
	}
}
