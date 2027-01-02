package api

import (
	"encoding/json"
	"net/http"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
)

// modelCatalogResponse is the GET /api/v1/models/catalog payload.
type modelCatalogResponse struct {
	// Version identifies the model catalog. A client that cached an earlier
	// copy compares it to tell whether its copy is current.
	Version string `json:"version"`
	// Source is where the catalog came from: "baseline" (this binary).
	Source string `json:"source"`
	// Catalog is the validated model catalog in the config/models.json
	// format: providers with their curated models, roles and defaults, and
	// the model contract of every CLI adapter.
	Catalog json.RawMessage `json:"catalog"`
}

// Catalog serves GET /api/v1/models/catalog: the runtime model catalog the
// server validated, with its version. It is instance-wide and holds no
// credential-specific availability; GET /api/v1/models lists what a
// workspace's credential can actually reach.
func (h *ModelsHandler) Catalog(w http.ResponseWriter, r *http.Request) {
	c := componentcatalog.Effective()
	writeJSON(w, http.StatusOK, modelCatalogResponse{
		Version: c.ModelsVersion,
		Source:  c.Source,
		Catalog: c.ModelsDocument(),
	})
}
