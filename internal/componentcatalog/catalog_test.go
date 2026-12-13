package componentcatalog

import (
	"bytes"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/config"
	"github.com/crewship-ai/crewship/internal/modelcatalog"
)

// The versions and roles the binary used before this package existed. Phase 1
// changes no behaviour, so the effective baseline must select exactly these.
func TestEffective_BaselineMatchesTheCompiledSelections(t *testing.T) {
	c := Effective()
	want := map[string]string{
		"CLAUDE_CODE": "2.1.337", "CODEX_CLI": "0.174.0", "GEMINI_CLI": "0.72.1",
		"OPENCODE": "2.4.5", "CURSOR_CLI": "2026.11.13-eacade1", "FACTORY_DROID": "1.12.1",
	}
	if len(c.CLIs) != len(want) {
		t.Fatalf("CLIs = %d, want %d", len(c.CLIs), len(want))
	}
	for adapter, version := range want {
		if got := c.CLIVersion(adapter); got != version {
			t.Errorf("%s = %q, want %q", adapter, got, version)
		}
	}
	if cli, _ := c.CLIFor("factory_droid"); cli.Managed {
		t.Error("Factory Droid runs a floating installer and must stay unmanaged")
	}
	if c.Source != SourceBaseline || !strings.HasPrefix(c.Version, "baseline-") || !strings.HasPrefix(c.ModelsVersion, "baseline-") {
		t.Errorf("version %q / %q, source %q", c.Version, c.ModelsVersion, c.Source)
	}
	if !bytes.Equal(c.ModelsDocument(), config.ModelsJSON) {
		t.Error("the served model document differs from config/models.json")
	}
	if top, err := c.RequireRole("anthropic", ModelRoleTop); err != nil || top == "" {
		t.Errorf("anthropic top = %q, %v", top, err)
	}
	if def, err := c.RequireDefault("ANTHROPIC"); err != nil || def != c.Models.DefaultModel("anthropic") {
		t.Errorf("anthropic default = %q, %v", def, err)
	}
	if _, err := c.RequireRole("ollama", ModelRoleTop); err == nil {
		t.Error("a live-only provider has no curated role")
	}
}

func TestEffective_VersionFollowsEveryPart(t *testing.T) {
	base, err := buildBaseline(config.ModelsJSON, baselineCLIs, "")
	if err != nil {
		t.Fatal(err)
	}
	same, _ := buildBaseline(config.ModelsJSON, baselineCLIs, "")
	if base.Version != same.Version {
		t.Fatal("the version is not deterministic")
	}
	clis := append([]CLI(nil), baselineCLIs...)
	clis[1].Version = "0.174.1"
	otherCLI, err := buildBaseline(config.ModelsJSON, clis, "")
	if err != nil {
		t.Fatal(err)
	}
	pin := "wordcraft=0.21.0=" + strings.Repeat("a", 64)
	otherCraft, err := buildBaseline(config.ModelsJSON, baselineCLIs, pin)
	if err != nil {
		t.Fatal(err)
	}
	if otherCLI.Version == base.Version || otherCraft.Version == base.Version {
		t.Error("a changed CLI or Craft pin must change the catalog version")
	}
	pricesDigest = func() string { return "other-snapshot" }
	otherPrices, err := buildBaseline(config.ModelsJSON, baselineCLIs, "")
	pricesDigest = modelcatalog.SnapshotSHA256
	if err != nil {
		t.Fatal(err)
	}
	if otherPrices.Version == base.Version {
		t.Error("a changed price snapshot must change the catalog version")
	}
	if otherCLI.ModelsVersion != base.ModelsVersion {
		t.Error("the model version must follow the model document only")
	}
}

func TestBuildBaseline_RefusesAnInvalidBaseline(t *testing.T) {
	noTop := []byte(`{"providers":{"anthropic":{"default":"a","models":[{"id":"a"}]}}}`)
	if _, err := buildBaseline(noTop, baselineCLIs, ""); err == nil || !strings.Contains(err.Error(), `role "top"`) {
		t.Errorf("missing required role: %v", err)
	}
	noDefault := []byte(`{"providers":{"anthropic":{"models":[{"id":"a","role":"top"}]}}}`)
	if _, err := buildBaseline(noDefault, baselineCLIs, ""); err == nil || !strings.Contains(err.Error(), "no default") {
		t.Errorf("missing default: %v", err)
	}
	clis := append([]CLI(nil), baselineCLIs...)
	clis[0].Version = "2.2.0"
	if _, err := buildBaseline(config.ModelsJSON, clis, ""); err == nil {
		t.Error("a baseline version outside its own range was accepted")
	}
}

// Craft pins that do not parse keep the old behaviour: the catalog loads, and
// Craft installation reports the error when it starts.
func TestCraftCatalog(t *testing.T) {
	pin := "wordcraft=0.21.0=" + strings.Repeat("a", 64)
	c, err := buildBaseline(config.ModelsJSON, baselineCLIs, pin)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := c.CraftCatalog("", "")
	if err != nil || cat.Operator || cat.Pins["wordcraft"].Version != "0.21.0" {
		t.Fatalf("release pins: %+v, %v", cat, err)
	}
	other := "wordcraft=0.22.0=" + strings.Repeat("b", 64)
	cat, err = c.CraftCatalog(other, "https://mirror.example/craft")
	if err != nil || !cat.Operator || cat.Pins["wordcraft"].Version != "0.22.0" || cat.BaseURL != "https://mirror.example/craft" {
		t.Fatalf("operator pins must replace the set: %+v, %v", cat, err)
	}

	broken, err := buildBaseline(config.ModelsJSON, baselineCLIs, "wordcraft=bad")
	if err != nil {
		t.Fatalf("broken Craft pins must not stop the catalog: %v", err)
	}
	if _, err := broken.CraftCatalog("", ""); err == nil {
		t.Error("broken release pins must still fail Craft installation")
	}
	if _, err := broken.CraftPins(); err == nil {
		t.Error("CraftPins hid the parse error")
	}
	if cat, err := broken.CraftCatalog(other, ""); err != nil || !cat.Operator {
		t.Errorf("operator pins replace broken release pins: %v", err)
	}
}

func TestParseModels_ProviderKeysCollide(t *testing.T) {
	_, err := ParseModels([]byte(`{"providers":{"openai":{"models":[{"id":"a"}]},"OPENAI":{"models":[{"id":"b"}]}}}`))
	if err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("colliding provider keys: %v", err)
	}
}

func TestParseModels_AdapterModelsInBothForms(t *testing.T) {
	c, err := ParseModels([]byte(`{"providers":{"x":{"models":[{"id":"a"}]}},"adapters":{"A":{"provider":"x","default":"a","models":["a",{"id":"b","label":"B"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Adapters["A"].Models; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("adapter models %v", got)
	}
	for _, a := range Effective().Models.Adapters {
		if len(a.Models) == 0 {
			t.Fatalf("a baseline adapter lists no models: %+v", a)
		}
	}
}

func TestParseModels_RolesAreUnique(t *testing.T) {
	_, err := ParseModels([]byte(`{"providers":{"x":{"models":[{"id":"a","role":"top"},{"id":"b","role":"top"}]}}}`))
	if err == nil || !strings.Contains(err.Error(), `role "top"`) {
		t.Fatalf("duplicate role: %v", err)
	}
}

func TestPrices_SnapshotValidates(t *testing.T) {
	if err := PricesErr(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(Prices().Providers()) == 0 {
		t.Fatal("empty price catalog")
	}
	if problems := ValidatePrices(Prices()); len(problems) > 0 {
		t.Fatalf("%d invalid rate cards, first: %s", len(problems), problems[0])
	}
}
