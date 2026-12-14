package llm

import (
	"strings"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
)

// The curated model set — the single source of truth for "what models exist"
// when a provider can't be reached live (no credential, network down, or the
// provider doesn't implement ModelLister) — is config/models.json, shared with
// the web bundle. internal/componentcatalog decodes and validates it; this file
// answers lookups from it. Keyed by provider identifier; the
// lookup is case-insensitive so both the API enum form ("ANTHROPIC") and the
// lowercase Provider.Name() form ("anthropic") resolve.
//
// The ids are bare aliases, no date suffixes (date-suffixed aliases 404
// against the Messages API), ordered most-capable-first so a UI that renders
// the list top-to-bottom presents the recommended default first.

// ModelRole is the catalog's sizing hint for a model: what the Guide reaches
// for when it has to pick a cheap, an everyday, or a top model for a crew.
type ModelRole = componentcatalog.ModelRole

const (
	ModelRoleCheap   = componentcatalog.ModelRoleCheap
	ModelRoleDefault = componentcatalog.ModelRoleDefault
	ModelRoleTop     = componentcatalog.ModelRoleTop
)

type (
	catalogProvider  = componentcatalog.Provider
	modelCatalogFile = componentcatalog.ModelCatalog
)

// currentCatalog is the curated model part of the effective component
// catalog, validated when it is built. Reading it here, at package init,
// keeps the old contract: a malformed baseline stops the binary at start
// instead of rendering every picker as "no models".
func currentCatalog() modelCatalogFile { return componentcatalog.Effective().Models }

var _ = currentCatalog()

func parseModelCatalog(raw []byte) (modelCatalogFile, error) {
	return componentcatalog.ParseModels(raw)
}

// AdapterDefaultModel is the catalog's default model id for a CLI adapter key
// ("CLAUDE_CODE", "CODEX_CLI", …), or "" for an unknown adapter. It is the
// model `crewship setup` and the web wizard both start a new workspace on.
func AdapterDefaultModel(adapterKey string) string {
	return currentCatalog().AdapterDefaultModel(adapterKey)
}

// HousekeepingModel is the model Crewship's own housekeeping uses for a provider —
// summarising memory, drafting a skill, probing a token, governance
// decisions: the catalog's `cheap` role, falling back to the provider default
// for a provider that marks none. These calls are billed to the customer and
// short, so the cheapest curated model is the right one by construction.
func HousekeepingModel(provider string) string {
	if id, ok := CuratedModelForRole(provider, ModelRoleCheap); ok {
		return id
	}
	return DefaultModel(provider)
}

func providerEntry(provider string) (catalogProvider, bool) {
	p, ok := currentCatalog().Providers[strings.ToLower(strings.TrimSpace(provider))]
	return p, ok
}

// CuratedModels returns the fallback model set for a provider, or nil when the
// provider has no curated list (e.g. OLLAMA, whose model set is purely local
// and must be discovered live via /api/tags — the catalog marks it live_only
// and its rows are picker suggestions, never a served list). The returned
// slice is freshly built so callers can sort/append freely.
func CuratedModels(provider string) []ModelInfo {
	p, ok := providerEntry(provider)
	if !ok || p.LiveOnly {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(provider))
	out := make([]ModelInfo, 0, len(p.Models))
	for _, m := range p.Models {
		out = append(out, ModelInfo{ID: m.ID, DisplayName: m.Label, Provider: key})
	}
	return out
}

// DefaultModel is the catalog's default id for a provider ("" when the
// provider is unknown or declares none). It is the id both the Guide's own
// agent and a newly created agent start on for that provider.
func DefaultModel(provider string) string {
	p, ok := providerEntry(provider)
	if !ok {
		return ""
	}
	return p.Default
}

// CuratedModelForRole returns the curated model the catalog marks with the
// given role for a provider, e.g. ("openai", ModelRoleCheap). ok is false when
// the provider has no curated list or no model carries that role.
func CuratedModelForRole(provider string, role ModelRole) (string, bool) {
	p, ok := providerEntry(provider)
	if !ok || p.LiveOnly {
		return "", false
	}
	for _, m := range p.Models {
		if m.Role == role {
			return m.ID, true
		}
	}
	return "", false
}
