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

// Range is the compatibility range compiled into this binary for one adapter:
// the CLI versions its parser and flags were tested with. Min is inclusive,
// Below exclusive. A catalog version outside it is ignored by this binary.
type Range struct {
	Min   string `json:"min"`
	Below string `json:"below"`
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
	// Compatible is the tested range of this binary.
	Compatible Range `json:"compatible"`
}

// baselineCLIs is the compiled baseline, in adapter order. Each range starts
// at the release this binary was tested with and stops before the next minor
// release (for Cursor, the next build day). Widening a range needs
// conformance evidence for the wider set, which a catalog cannot supply.
var baselineCLIs = []CLI{
	{Adapter: "CLAUDE_CODE", Version: "2.1.337", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "2.1.337", Below: "2.2.0"}},
	{Adapter: "CODEX_CLI", Version: "0.174.0", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "0.174.0", Below: "0.175.0"}},
	{Adapter: "GEMINI_CLI", Version: "0.72.1", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "0.72.1", Below: "0.73.0"}},
	{Adapter: "OPENCODE", Version: "2.4.5", Managed: true, Scheme: SchemeSemver, Compatible: Range{Min: "2.4.5", Below: "2.5.0"}},
	{Adapter: "CURSOR_CLI", Version: "2026.11.13-eacade1", Managed: true, Scheme: SchemeCursorBuild, Compatible: Range{Min: "2026.11.13", Below: "2026.11.14"}},
	// Factory's installer always fetches its current release; the version
	// only records what this build was tested with.
	{Adapter: "FACTORY_DROID", Version: "1.12.1", Managed: false, Scheme: SchemeSemver, Compatible: Range{Min: "1.12.1", Below: "1.13.0"}},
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
	hi, err := versionKey(c.Scheme, c.Compatible.Below)
	if err != nil {
		return fmt.Errorf("%s: range bound: %w", c.Adapter, err)
	}
	if compareKeys(v, lo) < 0 || compareKeys(v, hi) >= 0 {
		return fmt.Errorf("%s %s is outside the range this Crewship supports (>=%s <%s)", c.Adapter, version, c.Compatible.Min, c.Compatible.Below)
	}
	return nil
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
		hi, err := versionKey(c.Scheme, c.Compatible.Below)
		if err != nil {
			return fmt.Errorf("%s: range bound: %w", c.Adapter, err)
		}
		if compareKeys(lo, hi) >= 0 {
			return fmt.Errorf("%s: empty compatibility range", c.Adapter)
		}
		if err := c.Accepts(c.Version); err != nil {
			return err
		}
	}
	return nil
}
