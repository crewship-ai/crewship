package api

import "github.com/crewship-ai/crewship/internal/mooring"

type craftNativeDocumentQuotaResponse struct {
	UsedBytes  string `json:"usedBytes"`
	LimitBytes string `json:"limitBytes"`
	Warning    bool   `json:"warning"`
	Level      string `json:"level,omitempty"`
	Retention  string `json:"retention"`
}
type craftNativeDocumentResponse struct {
	craftNativeDocumentMetadata
	Bytes []byte `json:"bytes"`
}

type craftNativeDocumentMetadata struct {
	Version       string                           `json:"version"`
	LegacySource  bool                             `json:"legacySource,omitempty"`
	Format        string                           `json:"format,omitempty"`
	ApplicationID string                           `json:"applicationId"`
	EngineBuild   string                           `json:"engineBuild,omitempty"`
	EnginePin     string                           `json:"enginePin"`
	EditorBundle  string                           `json:"editorBundle"`
	EditorURL     string                           `json:"editorURL"`
	Quota         craftNativeDocumentQuotaResponse `json:"quota"`
	// ImportDropped is what a Word document's import left out, as the page
	// recorded it when it was created (mooring.NativeStore.ImportLoss).
	ImportDropped []mooring.WordDroppedMarkup `json:"importDropped,omitempty"`
}
type craftNativeRestoreResponse struct {
	Version    string `json:"version"`
	Durability string `json:"durability"`
	IssuedBy   string `json:"issuedBy"`
	Phase      string `json:"phase"`
}
