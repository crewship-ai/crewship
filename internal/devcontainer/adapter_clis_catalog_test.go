package devcontainer

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
)

// configHash hashes adapterCLIs whole. Reading the versions from the
// component catalog must leave every byte of it as the literal selection of
// #5871 had it, or every crew image would be rebuilt by a change that was
// meant to change nothing.
func TestAdapterCLIs_CatalogKeepsTheHashedRecipes(t *testing.T) {
	before := []AdapterCLI{
		{Adapter: "CLAUDE_CODE", Binary: "claude", MiseTool: "claude", Version: "2.1.346", FeatureIDs: []string{"claude-code"}},
		{Adapter: "CODEX_CLI", Binary: "codex", MiseTool: "codex", Version: "0.177.4"},
		{Adapter: "GEMINI_CLI", Binary: "gemini", MiseTool: "gemini-cli", Version: "0.73.0"},
		{Adapter: "OPENCODE", Binary: "opencode", MiseTool: "opencode", Version: "2.5.1"},
		{Adapter: "CURSOR_CLI", Binary: "cursor-agent", MiseTool: "cursor-agent", Version: "2026.12.10-bbb5732"},
		{Adapter: "FACTORY_DROID", Binary: "droid", Version: "1.33.0", InstallCommand: "curl -fsSL https://app.factory.ai/cli -o /tmp/droid-install.sh" +
			" && HOME=/tmp/droid-home sh /tmp/droid-install.sh" +
			" && install -m 0755 /tmp/droid-home/.local/bin/droid " + AgentBinDir + "/droid" +
			" && rm -rf /tmp/droid-install.sh /tmp/droid-home"},
	}
	want, _ := json.Marshal(before)
	got, _ := json.Marshal(adapterCLIs)
	if string(got) != string(want) {
		t.Fatalf("adapterCLIs changed:\n got %s\nwant %s", got, want)
	}
}

// Every recipe has a catalog entry and every catalog CLI has a recipe, with
// the same version.
func TestAdapterCLIs_MatchTheCatalog(t *testing.T) {
	cat := componentcatalog.Effective()
	if len(cat.CLIs) != len(adapterCLIs) {
		t.Fatalf("catalog has %d CLIs, recipes %d", len(cat.CLIs), len(adapterCLIs))
	}
	for i, a := range adapterCLIs {
		if cat.CLIs[i].Adapter != a.Adapter || cat.CLIs[i].Version != a.Version {
			t.Errorf("recipe %s %s, catalog %s %s", a.Adapter, a.Version, cat.CLIs[i].Adapter, cat.CLIs[i].Version)
		}
	}
}
