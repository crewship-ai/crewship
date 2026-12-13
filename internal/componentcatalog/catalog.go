// Package componentcatalog is the one place Crewship reads which agent CLI
// versions, models, prices and Craft packages it uses.
//
// Phase 1 of docs/prd/component-catalog.md: the effective catalog is the
// baseline compiled into this binary, validated once. Every Go consumer
// (provisioning, the curated model list and the runtime model endpoint,
// Paymaster rates, Craft installation) reads through this package, so a later
// phase can overlay a verified catalog without touching them again.
package componentcatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/config"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/modelcatalog"
)

// SourceBaseline marks a catalog built from this binary alone.
const SourceBaseline = "baseline"

// Catalog is one validated effective catalog. Treat it as read-only: it is
// shared by every caller.
type Catalog struct {
	// Version identifies the whole catalog (CLIs, models, prices and Craft
	// pins): "baseline-<digest>" for the compiled baseline. A catalog
	// document names it as the baseline it overlays.
	Version string
	// Source is SourceBaseline until a later phase applies a catalog.
	Source string
	// CLIs are the agent CLIs, in adapter order.
	CLIs []CLI
	// Models is the curated model catalog.
	Models ModelCatalog
	// ModelsVersion identifies the model part, so a client can tell whether
	// its copy is current.
	ModelsVersion string
	// modelsJSON is the validated model document, served to clients as is.
	modelsJSON json.RawMessage

	// craftPins is the Craft part, in the craftassets.ParsePins format.
	// craftErr is why it does not parse; Craft installation reports that
	// error when it starts, as it did before this package existed.
	craftPins string
	craftErr  error
}

var effective = sync.OnceValue(func() *Catalog {
	c, err := buildBaseline(config.ModelsJSON, baselineCLIs, craftassets.ReleasePins())
	if err != nil {
		// The baseline is compiled in: an invalid one is a build defect,
		// and internal/llm has always refused to start with it.
		panic(fmt.Sprintf("component catalog: %v", err))
	}
	return c
})

// Effective returns the effective catalog.
func Effective() *Catalog { return effective() }

func buildBaseline(modelsJSON []byte, clis []CLI, craftPins string) (*Catalog, error) {
	models, err := ParseModels(modelsJSON)
	if err != nil {
		return nil, fmt.Errorf("config/models.json: %w", err)
	}
	if err := models.validateRequiredRoles(); err != nil {
		return nil, fmt.Errorf("config/models.json: %w", err)
	}
	if err := validateCLIs(clis); err != nil {
		return nil, err
	}
	c := &Catalog{
		Source:        SourceBaseline,
		CLIs:          append([]CLI(nil), clis...),
		Models:        models,
		ModelsVersion: SourceBaseline + "-" + digest(modelsJSON),
		modelsJSON:    json.RawMessage(modelsJSON),
		craftPins:     craftPins,
	}
	if _, err := craftassets.ParsePins(craftPins); err != nil {
		c.craftErr = err
	}
	clisJSON, _ := json.Marshal(c.CLIs)
	c.Version = SourceBaseline + "-" + digest(modelsJSON, clisJSON, []byte(craftPins), []byte(pricesDigest()))
	return c, nil
}

// pricesDigest identifies the price snapshot. A variable so a test can show
// that a price change alone changes the catalog version.
var pricesDigest = modelcatalog.SnapshotSHA256

func digest(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:", len(p))
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// CLIFor returns the catalog entry for an adapter key.
func (c *Catalog) CLIFor(adapter string) (CLI, bool) {
	adapter = strings.ToUpper(strings.TrimSpace(adapter))
	for _, cli := range c.CLIs {
		if cli.Adapter == adapter {
			return cli, true
		}
	}
	return CLI{}, false
}

// CLIVersion is the selected version for an adapter key, or "".
func (c *Catalog) CLIVersion(adapter string) string {
	cli, _ := c.CLIFor(adapter)
	return cli.Version
}

// ModelsDocument is the validated model document in the config/models.json
// format, the same bytes the web bundle imports.
func (c *Catalog) ModelsDocument() json.RawMessage { return c.modelsJSON }

// RequireRole returns the model with a role the catalog guarantees (see
// requiredRoles). An error means the catalog is not the one it was validated
// as; callers report it instead of choosing a model themselves.
func (c *Catalog) RequireRole(provider string, role ModelRole) (string, error) {
	id, ok := c.Models.ModelForRole(provider, role)
	if !ok {
		return "", fmt.Errorf("component catalog %s: provider %q has no model with role %q", c.Version, provider, role)
	}
	return id, nil
}

// RequireDefault returns a provider default the catalog guarantees.
func (c *Catalog) RequireDefault(provider string) (string, error) {
	id := c.Models.DefaultModel(provider)
	if id == "" {
		return "", fmt.Errorf("component catalog %s: provider %q has no default model", c.Version, provider)
	}
	return id, nil
}

// Prices returns the model price catalog with its context tiers (the
// models.dev snapshot). It is decoded on first use and never panics: a
// corrupt snapshot reads as empty, and every price consumer then falls back
// to its own ceiling, as before this package existed. Hand-written rate
// tables in internal/paymaster keep priority over it.
func Prices() modelcatalog.Catalog { return modelcatalog.Default() }

// PricesErr reports why Prices came back empty, or nil.
func PricesErr() error { return modelcatalog.DefaultErr() }

// CraftCatalog is the Craft package catalog: the catalog's pins and the
// release download base, unless operator configuration replaces them.
func (c *Catalog) CraftCatalog(operatorPins, operatorBaseURL string) (craftassets.Catalog, error) {
	return craftassets.NewCatalog(c.craftPins, craftassets.ReleaseBaseURL(), operatorPins, operatorBaseURL)
}

// CraftPins returns the catalog's Craft pins, or the error they do not parse
// with.
func (c *Catalog) CraftPins() (map[string]craftassets.Pin, error) {
	if c.craftErr != nil {
		return nil, c.craftErr
	}
	return craftassets.ParsePins(c.craftPins)
}
