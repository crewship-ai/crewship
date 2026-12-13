package componentcatalog

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// VersionScheme is the version syntax an adapter's installer accepts. A
// catalog version is checked against it before anything compares or installs
// it, so a catalog can never hand an installer a selector, an option or a URL.
type VersionScheme string

const (
	// SchemeSemver is MAJOR.MINOR.PATCH with no prefix, pre-release or build
	// metadata (mise registry and npm releases).
	SchemeSemver VersionScheme = "semver"
	// SchemeCursorBuild is Cursor's dated build id, YYYY.MM.DD-<hex commit>.
	SchemeCursorBuild VersionScheme = "cursor-build"
)

// Range holds the hard technical bounds compiled into this binary for one
// adapter. Min is the oldest release whose flags and output the adapter
// needs, documented next to each baseline entry. Below is the exclusive
// ceiling: the next major, or for a 0.x CLI an explicit ceiling set only when
// a breaking change is known. An empty Below means no known ceiling and is
// allowed only for dated build ids, which have no major. The bounds do not
// say a version works: inside them, compatibility is proven by conformance
// evidence (see CLI.Conformance), not by a narrow range.
type Range struct {
	Min   string `json:"min"`
	Below string `json:"below,omitempty"`
}

// Conformance is signed evidence that a CLI version passed the conformance
// suite of one Crewship release line. Phase 3 reads it from the catalog
// document; the compiled baseline carries none, and its own selected
// version needs none.
type Conformance struct {
	ReleaseLine string `json:"release_line"`
	Version     string `json:"version"`
}

// CLI is the catalog entry of one agent CLI. The install recipe (binary, mise
// tool, feature ids, installer command) stays in internal/devcontainer: the
// catalog selects a version, it never names how or where to install it.
type CLI struct {
	// Adapter is the agents.cli_adapter value.
	Adapter string `json:"adapter"`
	// Version is the selected release.
	Version string `json:"version"`
	// Managed is true when Crewship pins the installed version itself. An
	// unmanaged CLI is installed by its vendor's floating installer, so the
	// version is a record of what was tested, not a guarantee of what runs.
	Managed bool `json:"managed"`
	// Scheme is the version syntax the adapter's installer accepts.
	Scheme VersionScheme `json:"scheme"`
	// Compatible holds the hard technical bounds of this binary.
	Compatible Range `json:"compatible"`
	// Conformance lists the versions inside the bounds with conformance
	// evidence. A version without it is not offered for automatic update and
	// is shown as untested with this Crewship.
	Conformance []Conformance `json:"conformance,omitempty"`
}

// Tested reports whether version is the baseline's own selection or has
// conformance evidence for this binary's release line.
func (c CLI) Tested(releaseLine, version string) bool {
	if version == c.Version {
		return true
	}
	for _, e := range c.Conformance {
		if e.ReleaseLine == releaseLine && e.Version == version {
			return true
		}
	}
	return false
}

// baselineCLIs is the compiled baseline, in adapter order. Each minimum is
// the oldest release the adapter is documented to work with; the evidence is
// named on each line. A wider range never makes a version usable on its own:
// that takes conformance evidence.
var baselineCLIs = []CLI{
	// --setting-sources and the measured tool surface: adapter_claude.go, 2.1.226.
	{Adapter: "CLAUDE_CODE", Version: "2.1.337", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "2.1.226", Below: "3.0.0"}},
	// The offered model gpt-6.1-terra needs 0.159.0 (config/models.json);
	// exec --json --skip-git-repo-check since 0.153.2 (adapter_codex.go).
	{Adapter: "CODEX_CLI", Version: "0.174.0", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "0.159.0", Below: "1.0.0"}},
	// -p --output-format stream-json: adapter_gemini.go, 0.68.0.
	{Adapter: "GEMINI_CLI", Version: "0.72.1", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "0.68.0", Below: "1.0.0"}},
	// run --standalone --format json: adapter_opencode.go, 2.3.0.
	{Adapter: "OPENCODE", Version: "2.4.5", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "2.3.0", Below: "3.0.0"}},
	// -p --force --stream-partial-output: the first build Crewship pinned, a
	// historical pin rather than a known failure of older builds. Dated builds
	// have no major, so there is no ceiling until a break is known.
	{Adapter: "CURSOR_CLI", Version: "2026.11.13-eacade1", Managed: true, Scheme: SchemeCursorBuild, Compatible: Range{Min: "2026.11.13"}},
	// Factory's installer always fetches its current release; the version
	// only records what this build was tested with, and the minimum is that
	// historical pin.
	{Adapter: "FACTORY_DROID", Version: "1.12.1", Managed: false, Scheme: SchemeSemver, Compatible: Range{Min: "1.12.1", Below: "2.0.0"}},
}

var (
	semverPattern      = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)
	cursorBuildPattern = regexp.MustCompile(`^([0-9]{4})\.([0-9]{2})\.([0-9]{2})-[0-9a-f]{7,12}$`)
	cursorDatePattern  = regexp.MustCompile(`^([0-9]{4})\.([0-9]{2})\.([0-9]{2})$`)
)

// ValidVersion reports whether v is a version the scheme's installer accepts.
func ValidVersion(scheme VersionScheme, v string) error {
	switch scheme {
	case SchemeSemver:
		if !semverPattern.MatchString(v) {
			return fmt.Errorf("version %q is not MAJOR.MINOR.PATCH", v)
		}
	case SchemeCursorBuild:
		m := cursorBuildPattern.FindStringSubmatch(v)
		if m == nil || !validDate(m[1], m[2], m[3]) {
			return fmt.Errorf("version %q is not a Cursor build id YYYY.MM.DD-<commit>", v)
		}
	default:
		return fmt.Errorf("unknown version scheme %q", scheme)
	}
	return nil
}

// validDate reports whether y.m.d is a real calendar day from 2000 on.
func validDate(y, m, d string) bool {
	yy, _ := strconv.Atoi(y)
	mm, _ := strconv.Atoi(m)
	dd, _ := strconv.Atoi(d)
	if yy < 2000 || mm < 1 || mm > 12 || dd < 1 {
		return false
	}
	t := time.Date(yy, time.Month(mm), dd, 0, 0, 0, 0, time.UTC)
	return t.Year() == yy && t.Month() == time.Month(mm) && t.Day() == dd
}

// versionKey turns a version (or a range bound) into comparable integers.
// Cursor builds compare by date; the commit suffix does not order them.
func versionKey(scheme VersionScheme, v string) ([3]int, error) {
	var parts []string
	switch scheme {
	case SchemeSemver:
		if !semverPattern.MatchString(v) {
			return [3]int{}, fmt.Errorf("version %q is not MAJOR.MINOR.PATCH", v)
		}
		parts = strings.Split(v, ".")
	case SchemeCursorBuild:
		date := v
		if i := strings.IndexByte(v, '-'); i >= 0 {
			date = v[:i]
		}
		m := cursorDatePattern.FindStringSubmatch(date)
		if m == nil || !validDate(m[1], m[2], m[3]) {
			return [3]int{}, fmt.Errorf("version %q is not a Cursor build date", v)
		}
		parts = m[1:]
	default:
		return [3]int{}, fmt.Errorf("unknown version scheme %q", scheme)
	}
	var k [3]int
	for i, p := range parts {
		k[i], _ = strconv.Atoi(p)
	}
	return k, nil
}

func compareKeys(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Accepts reports whether version is valid for the adapter's installer and
// inside the range this binary was tested with.
func (c CLI) Accepts(version string) error {
	if err := ValidVersion(c.Scheme, version); err != nil {
		return fmt.Errorf("%s: %w", c.Adapter, err)
	}
	v, _ := versionKey(c.Scheme, version)
	lo, err := versionKey(c.Scheme, c.Compatible.Min)
	if err != nil {
		return fmt.Errorf("%s: range minimum: %w", c.Adapter, err)
	}
	if compareKeys(v, lo) < 0 {
		return fmt.Errorf("%s %s is outside the range this Crewship supports (%s)", c.Adapter, version, c.Compatible)
	}
	if c.Compatible.Below == "" {
		return nil
	}
	hi, err := versionKey(c.Scheme, c.Compatible.Below)
	if err != nil {
		return fmt.Errorf("%s: range bound: %w", c.Adapter, err)
	}
	if compareKeys(v, hi) >= 0 {
		return fmt.Errorf("%s %s is outside the range this Crewship supports (%s)", c.Adapter, version, c.Compatible)
	}
	return nil
}

// String renders the bounds as ">=MIN <BELOW", or ">=MIN" without a ceiling.
func (r Range) String() string {
	if r.Below == "" {
		return ">=" + r.Min
	}
	return ">=" + r.Min + " <" + r.Below
}

// exceedsCeiling reports whether version is at or above the range's ceiling.
func (c CLI) exceedsCeiling(version string) bool {
	if c.Compatible.Below == "" {
		return false
	}
	v, err := versionKey(c.Scheme, version)
	if err != nil {
		return false
	}
	hi, err := versionKey(c.Scheme, c.Compatible.Below)
	return err == nil && compareKeys(v, hi) >= 0
}

// validateCLIs checks the baseline: known schemes, one entry per adapter,
// a non-empty range that contains the selected version.
func validateCLIs(clis []CLI) error {
	seen := map[string]bool{}
	for _, c := range clis {
		if c.Adapter == "" || c.Adapter != strings.ToUpper(strings.TrimSpace(c.Adapter)) {
			return fmt.Errorf("CLI adapter %q is not a canonical adapter key", c.Adapter)
		}
		if seen[c.Adapter] {
			return fmt.Errorf("CLI adapter %s listed twice", c.Adapter)
		}
		seen[c.Adapter] = true
		lo, err := versionKey(c.Scheme, c.Compatible.Min)
		if err != nil {
			return fmt.Errorf("%s: range minimum: %w", c.Adapter, err)
		}
		if c.Compatible.Below == "" {
			if c.Scheme != SchemeCursorBuild {
				return fmt.Errorf("%s: a %s range needs a ceiling", c.Adapter, c.Scheme)
			}
		} else {
			hi, err := versionKey(c.Scheme, c.Compatible.Below)
			if err != nil {
				return fmt.Errorf("%s: range bound: %w", c.Adapter, err)
			}
			if compareKeys(lo, hi) >= 0 {
				return fmt.Errorf("%s: empty compatibility range", c.Adapter)
			}
		}
		if err := c.Accepts(c.Version); err != nil {
			return err
		}
	}
	return nil
}
