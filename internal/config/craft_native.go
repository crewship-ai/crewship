package config

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/editororigin"
)

// CraftNativeConfig controls the explicit whole-native single-editor profile.
// Existing document formats remain unchanged when enabled.
type CraftNativeConfig struct {
	Enabled         bool                                  `yaml:"enabled"`
	AgentsEnabled   bool                                  `yaml:"agents_enabled"`
	Profiles        map[string]CraftNativeDocumentProfile `yaml:"profiles"`
	EditorBundleDir string                                `yaml:"editor_bundle_dir"`
	// ComponentsDir holds the installed Word and Sheet packages (#5315).
	// Empty means <data dir>/craft-components.
	ComponentsDir string `yaml:"components_dir"`
	// The operator pins the entire local catalog, including exact editor and CLI digests.
	CatalogDir    string `yaml:"catalog_dir"`
	CatalogSHA256 string `yaml:"catalog_sha256"`
	CatalogApps   string `yaml:"catalog_apps"`
	// ComponentPins replaces the packages this release trusts
	// ("<application>=<version>=<manifest sha256>", comma separated): a
	// development build, or an operator-qualified package. Only operator
	// startup configuration can name one.
	ComponentPins string `yaml:"component_pins"`
	// ComponentURL replaces where the packages are downloaded from (a
	// mirror). A package is installed only if it matches a pin.
	ComponentURL string `yaml:"component_url"`
	// RetainedWordPin names one earlier trusted WordCraft package instead of
	// the release's earlier packages (by default every earlier release pin).
	// "off" explicitly revokes them.
	RetainedWordPin string `yaml:"retained_word_pin"`
	// RetainedWordArchive optionally stages the package from a local file,
	// including on an offline restore. Its manifest must match the pin.
	RetainedWordArchive string `yaml:"retained_word_archive"`
	// EnabledFromEnv and AgentsEnabledFromEnv record that
	// CREWSHIP_CRAFT_NATIVE_ENABLED / _AGENTS_ENABLED fixed the value; Admin
	// then shows the setting as fixed by the server configuration.
	EnabledFromEnv       bool `yaml:"-"`
	AgentsEnabledFromEnv bool `yaml:"-"`
}

// CraftNativeDocumentProfile names an operator-qualified native release.
// Request bodies cannot override these executable or compatibility bindings.
type CraftNativeDocumentProfile struct {
	Application    string `yaml:"application"`
	EngineRevision string `yaml:"engine_revision"`
	CLIPath        string `yaml:"cli_path"`
	CLISHA256      string `yaml:"cli_sha256"`
	EditorBundle   string `yaml:"editor_bundle"`
	EditorURL      string `yaml:"editor_url"`
}

// ResolveEditorBundles preserves an active legacy mount and adds only explicit
// native pins. Native-only mode must not activate a disabled legacy allowlist.
func (c CraftNativeConfig) ResolveEditorBundles(g GridCraftConfig, legacyEnabled bool) (string, []string, error) {
	if !c.Enabled || len(c.Profiles) == 0 {
		return g.EditorBundleDir, append([]string{}, g.EditorBundles...), nil
	}
	if c.EditorBundleDir == "" || !filepath.IsAbs(c.EditorBundleDir) || filepath.Clean(c.EditorBundleDir) != c.EditorBundleDir || strings.ContainsRune(c.EditorBundleDir, 0) {
		return "", nil, errors.New("craft_native.editor_bundle_dir must name a clean absolute qualified bundle directory")
	}
	editorBase := editororigin.SameHostPrefix
	if g.EditorOrigin != "" {
		editorBase = editororigin.CanonicalOrigin(g.EditorOrigin)
		if editorBase == "" || !strings.HasPrefix(editorBase, "https://") {
			return "", nil, errors.New("native editor requires a valid qualified HTTPS editor origin")
		}
	}
	if legacyEnabled && g.EditorBundleDir != c.EditorBundleDir {
		return "", nil, errors.New("native and active legacy editor bundle directories must match explicitly")
	}
	var bundles []string
	if legacyEnabled {
		bundles = append(bundles, g.EditorBundles...)
	}
	seen := map[string]bool{}
	for _, pin := range bundles {
		seen[pin] = true
	}
	keys := make([]string, 0, len(c.Profiles))
	for key := range c.Profiles {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		p := c.Profiles[key]
		if (key != "wordcraft" && key != "gridcraft") || key != p.Application || !editororigin.IsDigest(p.EditorBundle) || p.EditorURL != editorBase+editororigin.BundlePrefix+p.EditorBundle+"/index.html" {
			return "", nil, errors.New("native application bundle pin or server-owned URL is invalid")
		}
		if !seen[p.EditorBundle] {
			bundles = append(bundles, p.EditorBundle)
			seen[p.EditorBundle] = true
		}
	}
	if len(bundles) > 4 {
		return "", nil, errors.New("combined native and legacy editor bundle allowlist exceeds four pins")
	}
	return c.EditorBundleDir, bundles, nil
}

// Only operator startup environment may choose these release bindings. Presence,
// including an empty value, overrides YAML; qualification remains fail-closed.
func applyCraftNativeEnv(c *CraftNativeConfig) {
	if value, ok := os.LookupEnv("CREWSHIP_CRAFT_NATIVE_AGENTS_ENABLED"); ok {
		c.AgentsEnabled = value == "true" || value == "1"
		c.AgentsEnabledFromEnv = true
	}
	for name, field := range map[string]*string{"CREWSHIP_CRAFT_COMPONENTS_DIR": &c.ComponentsDir,
		"CREWSHIP_CRAFT_CATALOG_APPS": &c.CatalogApps,
		"CREWSHIP_CRAFT_CATALOG_DIR":  &c.CatalogDir, "CREWSHIP_CRAFT_CATALOG_SHA256": &c.CatalogSHA256,
		"CREWSHIP_CRAFT_COMPONENT_PINS": &c.ComponentPins, "CREWSHIP_CRAFT_COMPONENT_URL": &c.ComponentURL,
		"CREWSHIP_CRAFT_RETAINED_WORD_PIN": &c.RetainedWordPin, "CREWSHIP_CRAFT_RETAINED_WORD_ARCHIVE": &c.RetainedWordArchive} {
		if value, ok := os.LookupEnv(name); ok {
			*field = value
		}
	}
	if value, ok := os.LookupEnv("CREWSHIP_CRAFT_NATIVE_EDITOR_BUNDLE_DIR"); ok {
		c.EditorBundleDir = value
	}
	// Keep the complete public names explicit so runtime and source inventory
	// share the same closed operator surface.
	for _, app := range []struct {
		application string
		names       [5]string
	}{
		{"wordcraft", [5]string{"CREWSHIP_CRAFT_NATIVE_WORD_ENGINE_REVISION", "CREWSHIP_CRAFT_NATIVE_WORD_CLI_PATH", "CREWSHIP_CRAFT_NATIVE_WORD_CLI_SHA256", "CREWSHIP_CRAFT_NATIVE_WORD_EDITOR_BUNDLE", "CREWSHIP_CRAFT_NATIVE_WORD_EDITOR_URL"}},
		{"gridcraft", [5]string{"CREWSHIP_CRAFT_NATIVE_GRID_ENGINE_REVISION", "CREWSHIP_CRAFT_NATIVE_GRID_CLI_PATH", "CREWSHIP_CRAFT_NATIVE_GRID_CLI_SHA256", "CREWSHIP_CRAFT_NATIVE_GRID_EDITOR_BUNDLE", "CREWSHIP_CRAFT_NATIVE_GRID_EDITOR_URL"}},
	} {
		profile := c.Profiles[app.application]
		changed := false
		fields := []*string{&profile.EngineRevision, &profile.CLIPath, &profile.CLISHA256, &profile.EditorBundle, &profile.EditorURL}
		for i, name := range app.names {
			if value, ok := os.LookupEnv(name); ok {
				*fields[i] = value
				changed = true
			}
		}
		if changed {
			profile.Application = app.application
			if c.Profiles == nil {
				c.Profiles = make(map[string]CraftNativeDocumentProfile)
			}
			c.Profiles[app.application] = profile
		}
	}
}
