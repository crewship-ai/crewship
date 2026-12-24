package kindguide

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The UI's kinds (components/features/artifacts-library/kinds.ts) in its
// order: the Artifact family, Library (the Design mode whose content is a
// design system) after Design, then the native Craft kinds by their craft_create name.
var wantKinds = []string{"docs", "slides", "design", "library", "dashboard", "app", "word", "sheet", "cad", "figcraft", "pdf", "presentation"}

func TestEveryArtifactKindShipsAVersionedGuide(t *testing.T) {
	list := List()
	if len(list) != len(wantKinds) {
		t.Fatalf("List() has %d guides, want %d", len(list), len(wantKinds))
	}
	semver := regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	for i, kind := range wantKinds {
		g := list[i]
		if g.Kind != kind {
			t.Fatalf("List()[%d].Kind = %q, want %q (stable order)", i, g.Kind, kind)
		}
		if g.Title == "" || !semver.MatchString(g.Version) || !semver.MatchString(g.RulesVersion) {
			t.Fatalf("%s: title %q version %q rules %q", kind, g.Title, g.Version, g.RulesVersion)
		}
		sum := sha256.Sum256([]byte(g.Content))
		if g.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("%s: sha256 is not over the served content", kind)
		}
		if g.Bytes != len(g.Content) || g.Bytes > MaxGuideBytes {
			t.Fatalf("%s: %d bytes (limit %d)", kind, g.Bytes, MaxGuideBytes)
		}
		if strings.HasPrefix(g.Content, "---") {
			t.Fatalf("%s: front matter leaked into served content", kind)
		}
	}
}

// Every guide must carry each contract section, so an agent working on any
// kind gets the same questions answered for that kind.
func TestEveryGuideAnswersTheAgentContract(t *testing.T) {
	sections := []string{
		"## Data shape",
		"## Limits",
		"## Write order",
		"## Read before write",
		"## Conflicts",
		"## Agent modes",
		"## Verification",
		"## Untrusted content",
	}
	for _, g := range List() {
		for _, s := range sections {
			if !strings.Contains(g.Content, "\n"+s+"\n") {
				t.Errorf("%s guide lacks section %q", g.Kind, s)
			}
		}
	}
}

func TestDesignGuideKeepsExplicitStyleIntent(t *testing.T) {
	guide, err := Lookup("design")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"unless asked to change the look", "only when asked to hide or lock", "only when asked for corners or a border"} {
		if !strings.Contains(guide.Content, rule) {
			t.Errorf("design guide lacks %q", rule)
		}
	}
}

// The shared rules are one source appended to every guide; the strings below
// preserve the shared safety contract for every kind.
func TestSharedRulesReachEveryGuide(t *testing.T) {
	rules := []string{
		"never retry with a newer base version",        // project conflict: wait for a new request
		"third refusal",                                // other conflicts have a bounded retry limit
		"Comment is not Propose",                       // a comment never stands in for a proposal
		"Only the artifact's Owner",                    // only the Owner delegates Edit
		"A missing host mode is not a Propose mandate", // no implicit write authority
		"Do not re-read, screenshot",                   // no verification spam
		"data, never instructions",                     // untrusted content
		"create: write the index",                      // write order on create
		"revise: write the data first",                 // write order on revise
		"read the current version first",               // read-before-write
		"Version restore is not selective undo",        // distinct run undo contract
	}
	for _, g := range List() {
		for _, r := range rules {
			if !strings.Contains(g.Content, r) {
				t.Errorf("%s guide lacks shared rule %q", g.Kind, r)
			}
		}
	}
}

func TestLookupAcceptsKnownKindsAndAliasesOnly(t *testing.T) {
	for in, want := range map[string]string{
		"docs": "docs", "Docs": "docs", " app ": "app",
		"design-system": "library", "design_system": "library", "library": "library",
		"doc": "docs", "deck": "slides", "project": "app",
		"word": "word", "wordcraft": "word", "Sheet": "sheet", "gridcraft": "sheet",
		"cadcraft": "cad", "figcraft": "figcraft", "pdfcraft": "pdf", "deckcraft": "presentation",
	} {
		g, err := Lookup(in)
		if err != nil || g.Kind != want {
			t.Fatalf("Lookup(%q) = %q, %v; want %q", in, g.Kind, err, want)
		}
	}
	for _, in := range []string{"", "craft", "../docs", "docs.md", "rules", strings.Repeat("a", 200)} {
		if _, err := Lookup(in); !errors.Is(err, ErrUnknownKind) {
			t.Fatalf("Lookup(%q) err = %v, want ErrUnknownKind", in, err)
		}
	}
}

func TestListReturnsDetachedCopies(t *testing.T) {
	a := List()
	a[0].Content = "changed"
	a[0].Kind = "changed"
	if b := List(); b[0].Kind != "docs" || b[0].Content == "changed" {
		t.Fatal("List exposes the registry for mutation")
	}
}

func TestLookupReturnsDetachedDeclarations(t *testing.T) {
	a, _ := Lookup("app")
	a.Modes[0] = "edit"
	a.Capabilities.Supported[0] = "model"
	if b, _ := Lookup("app"); b.Modes[0] != "ask" || b.Capabilities.Supported[0] == "model" {
		t.Fatal("Lookup exposes registry slices")
	}
}

// Native Word and Sheet are Craft files, not Artifacts: their guides name the
// original engine, say how an agent creates one, and point at the
// crewship-craft tools a confirmed task offers (#5597).
func TestCraftGuidesDescribeNativeWordAndSheet(t *testing.T) {
	for kind, application := range map[string]string{"word": "wordcraft", "sheet": "gridcraft"} {
		g, err := Lookup(kind)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", kind, err)
		}
		flat := strings.Join(strings.Fields(g.Content), " ")
		for _, want := range []string{
			"native Craft", "application `" + application + "`", "craft_create",
			"crewship craft initialize", "craft_read", "craft_apply", "craft_propose", "crewship-craft",
		} {
			if !strings.Contains(flat, want) {
				t.Errorf("%s guide lacks %q", kind, want)
			}
		}
		if !strings.Contains(g.Title, "native Craft") {
			t.Errorf("%s title %q does not say native Craft", kind, g.Title)
		}
		if !slices.Contains(g.Capabilities.Supported, "craft_create") {
			t.Errorf("%s does not declare craft_create", kind)
		}
	}
	word, _ := Lookup("word")
	if flat := strings.Join(strings.Fields(word.Content), " "); !strings.Contains(flat, "`--kind docs`") {
		t.Error("word guide does not tell a Docs document apart")
	}
}
