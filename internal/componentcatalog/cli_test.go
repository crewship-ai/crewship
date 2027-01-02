package componentcatalog

import (
	"strings"
	"testing"
)

func TestValidVersion(t *testing.T) {
	for _, tc := range []struct {
		scheme VersionScheme
		v      string
		ok     bool
	}{
		{SchemeSemver, "0.174.0", true},
		{SchemeSemver, "2.1.337", true},
		{SchemeSemver, "v0.174.0", false},
		{SchemeSemver, "0.174", false},
		{SchemeSemver, "0.174.0-rc.1", false},
		{SchemeSemver, "01.2.3", false},
		{SchemeSemver, "latest", false},
		{SchemeSemver, "ref:main", false},
		{SchemeSemver, "https://example.com/cli.tgz", false},
		{SchemeSemver, "1.2.3 --force", false},
		{SchemeCursorBuild, "2026.11.13-eacade1", true},
		{SchemeCursorBuild, "2026.13.13-eacade1", false},
		{SchemeCursorBuild, "2026.02.31-abcdef1", false},
		{SchemeCursorBuild, "2025.02.29-abcdef1", false},
		{SchemeCursorBuild, "2028.02.29-abcdef1", true},
		{SchemeCursorBuild, "2026.11.13", false},
		{SchemeCursorBuild, "2026.11.13-EACADE1", false},
		{SchemeCursorBuild, "2026.11.13-eacade1;rm", false},
		{"npm", "1.2.3", false},
	} {
		if err := ValidVersion(tc.scheme, tc.v); (err == nil) != tc.ok {
			t.Errorf("ValidVersion(%s, %q) = %v, want ok=%v", tc.scheme, tc.v, err, tc.ok)
		}
	}
}

func TestCLIAccepts_Range(t *testing.T) {
	codex, _ := Effective().CLIFor("CODEX_CLI")
	for v, ok := range map[string]bool{"0.159.0": true, "0.174.0": true, "0.177.4": true, "0.999.9": true, "0.158.9": false, "1.0.0": false} {
		if err := codex.Accepts(v); (err == nil) != ok {
			t.Errorf("codex %s: %v, want ok=%v", v, err, ok)
		}
	}
	cursor, _ := Effective().CLIFor("CURSOR_CLI")
	for v, ok := range map[string]bool{"2026.11.13-0123abc": true, "2030.01.01-eacade1": true, "2026.11.12-eacade1": false} {
		if err := cursor.Accepts(v); (err == nil) != ok {
			t.Errorf("cursor %s: %v, want ok=%v", v, err, ok)
		}
	}
	if err := codex.Accepts("1.0.0"); err == nil || !strings.Contains(err.Error(), ">=0.159.0 <1.0.0") {
		t.Errorf("the refusal must name the supported range: %v", err)
	}
}

// The bounds are hard technical limits, not a tested matrix: every CLI update
// selected by #5871 must fall inside them, or the catalog would block the
// updates it exists to deliver.
func TestBaselineBounds_AcceptTheNextSelectedUpdates(t *testing.T) {
	for adapter, version := range map[string]string{
		"CLAUDE_CODE":   "2.1.346",
		"CODEX_CLI":     "0.177.4",
		"GEMINI_CLI":    "0.73.0",
		"OPENCODE":      "2.5.1",
		"CURSOR_CLI":    "2026.12.10-bbb5732",
		"FACTORY_DROID": "1.33.0",
	} {
		cli, ok := Effective().CLIFor(adapter)
		if !ok {
			t.Fatalf("%s missing", adapter)
		}
		if err := cli.Accepts(version); err != nil {
			t.Errorf("%s %s refused: %v", adapter, version, err)
		}
	}
}

// Inside the bounds, only the baseline's own selection counts as tested until
// conformance evidence names a version for this release line.
func TestCLITested(t *testing.T) {
	cli := CLI{Adapter: "CODEX_CLI", Version: "0.174.0", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "0.159.0", Below: "1.0.0"}}
	if !cli.Tested("1.0", "0.174.0") {
		t.Error("the baseline selection is tested by definition")
	}
	if cli.Tested("1.0", "0.177.4") {
		t.Error("a version without evidence counted as tested")
	}
	cli.Conformance = []Conformance{{ReleaseLine: "1.0", Version: "0.177.4"}}
	if !cli.Tested("1.0", "0.177.4") || cli.Tested("1.1", "0.177.4") {
		t.Error("evidence applies to its own release line only")
	}
}

func TestValidateCLIs(t *testing.T) {
	base := CLI{Adapter: "CODEX_CLI", Version: "0.174.0", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "0.174.0", Below: "0.175.0"}}
	mutate := func(f func(*CLI)) []CLI { c := base; f(&c); return []CLI{c} }
	for name, clis := range map[string][]CLI{
		"duplicate":         {base, base},
		"lowercase key":     mutate(func(c *CLI) { c.Adapter = "codex_cli" }),
		"empty range":       mutate(func(c *CLI) { c.Compatible.Below = "0.174.0" }),
		"inverted range":    mutate(func(c *CLI) { c.Compatible = Range{Min: "0.175.0", Below: "0.174.0"} }),
		"outside range":     mutate(func(c *CLI) { c.Version = "0.175.0" }),
		"invalid bound":     mutate(func(c *CLI) { c.Compatible.Below = "next" }),
		"semver no ceiling": mutate(func(c *CLI) { c.Compatible.Below = "" }),
		"unknown scheme":    mutate(func(c *CLI) { c.Scheme = "npm" }),
		"selector version":  mutate(func(c *CLI) { c.Version = "latest" }),
	} {
		if err := validateCLIs(clis); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := validateCLIs(baselineCLIs); err != nil {
		t.Fatalf("baseline: %v", err)
	}
}
