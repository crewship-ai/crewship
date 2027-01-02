package seeddata

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/crewship-ai/crewship/internal/pages"
)

// PageDef is one demo page: the spec a human would author, plus a payload per
// panel so the seeded page arrives with something on it.
//
// The payloads live beside the spec rather than in a second file because they
// are the same decision: a demo panel and the number it shows are authored
// together, and splitting them is how one gets renamed without the other.
type PageDef struct {
	Slug        string `yaml:"slug"`
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// Owner hands the page to a crew ("crew/<slug>"). Empty means the seeding
	// account keeps it.
	//
	// This is the page's owner, which is a different question from a panel's
	// owner: the panel's owner decides who may SEE it, and the page's decides
	// who may hand-write a script-produced panel and edit the spec. Naming a
	// crew here is what makes the demo a team's board rather than one account's
	// — isPageOwner counts every member of the owning crew
	// (internal/api/pages_authz.go), so anyone in that crew can correct a panel
	// by hand without a grant and without waiting for the producer.
	//
	// It is NOT part of the page document a human authors: ownership is decided
	// once, at creation, and moving it afterwards is a transfer with its own
	// rules. It rides on the create request, exactly as `crewship page create
	// --owner` does.
	Owner   string               `yaml:"owner,omitempty"`
	Panels  []PagePanelDef       `yaml:"panels"`
	Project *pages.SourceProject `yaml:"-"`
}

// PagePanelDef is a panel's spec with its demo payload attached.
//
// `Demo` is deliberately `any`: it is the producer's payload, judged by the
// panel's own schema on the server. Typing it here would mean a second,
// weaker copy of five JSON Schemas that could disagree with them — and the
// disagreement would surface as a seed that fails against a schema it claims
// to satisfy.
type PagePanelDef struct {
	ID       string `yaml:"id"`
	Schema   string `yaml:"schema"`
	Title    string `yaml:"title,omitempty"`
	Icon     string `yaml:"icon,omitempty"`
	Tab      string `yaml:"tab,omitempty"`
	Owner    string `yaml:"owner"`
	Producer string `yaml:"producer"`
	SLA      string `yaml:"sla"`
	Span     int    `yaml:"span,omitempty"`
	// An approval story runs only when a person presses its action. The
	// routine-owned panels begin with a labelled sample instead of creating a
	// pending Inbox decision during every seed or re-seed.
	SkipSeedRun bool `yaml:"skip_seed_run,omitempty"`

	// The authored half — the sensor, the buttons and the publication flag.
	//
	// All three are `any` for the reason `Demo` is: they are judged by the
	// server, which owns the grammar. A wake predicate is checked against the
	// panel's own schema, an action's routine has to exist, and `public` is
	// governed by the publication rules. Typing them here would be a second,
	// weaker copy of that grammar, and the copy that drifts is always the one
	// nobody runs.
	//
	// They are carried at all because a catalogue that could only declare the
	// display half would demo half the feature: PRD §0 says the panel is a
	// sensor, and a seeded page with no gate never shows that.
	Wake      any  `yaml:"wake,omitempty"`
	OnFailure any  `yaml:"on_failure,omitempty"`
	Actions   any  `yaml:"actions,omitempty"`
	Public    bool `yaml:"public,omitempty"`

	// Demo fills the panel while it is empty; it never replaces what a run or a
	// person wrote there. A routine-owned panel says in the payload that it is
	// a sample.
	Demo any `yaml:"demo,omitempty"`
}

// Pages is the demo catalogue, loaded at package init like every other one.
var Pages = mustLoadPages()

//go:embed catalogue_page.tsx
var cataloguePageTSX string

//go:embed catalogue_page.css
var cataloguePageCSS string

// catalogueProject reuses the pinned, offline-buildable Crewship Lab project
// toolchain while giving each panel Page the same blue client-facing shell.
func catalogueProject(description string) *pages.SourceProject {
	base := OperationsApp.Project
	project := &pages.SourceProject{Format: base.Format, Runtime: base.Runtime, Files: append([]pages.ProjectFile(nil), base.Files...)}
	for i := range project.Files {
		switch project.Files[i].Path {
		case "src/main.tsx":
			project.Files[i].Content = strings.ReplaceAll(cataloguePageTSX, "__PAGE_DESCRIPTION__", strconv.Quote(description))
		case "src/style.css":
			project.Files[i].Content = cataloguePageCSS
		}
	}
	if err := project.Validate(); err != nil {
		panic(fmt.Sprintf("seeddata: catalogue Page source: %v", err))
	}
	return project
}

// sampleStatus is the invented state of a workspace that the Lab pages show next
// to the live measurement. The Lab samples below use the same numbers.
func sampleStatus() any {
	return map[string]any{"items": []map[string]string{
		{"name": "Sample result", "state": "ok", "label": "Invented numbers, not measured here"},
		{"name": "Runs today", "state": "ok", "label": "128"},
		{"name": "Crews", "state": "ok", "label": "3"},
		{"name": "Memory", "state": "ok", "label": "1,236 MB"},
		{"name": "Response time", "state": "ok", "label": "240 ms"},
	}}
}

// sampleMemory looks like a measurement of the Operations container; the unit
// says that it is not one.
func sampleMemory() any {
	return map[string]any{"value": 348, "unit": "MB (sample)", "sparkline": []int{322, 326, 331, 329, 338, 344, 341, 348}}
}

func mustLoadPages() []PageDef {
	data, err := builtinFS.ReadFile("builtin/pages.yaml")
	if err != nil {
		panic(fmt.Sprintf("seeddata: read builtin/pages.yaml: %v", err))
	}
	var doc struct {
		Pages []PageDef `yaml:"pages"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		panic(fmt.Sprintf("seeddata: parse builtin/pages.yaml: %v", err))
	}
	// Same fail-fast as the other catalogues: a renamed top-level key would
	// otherwise disable page seeding silently, and "the demo has no pages" is
	// indistinguishable from "the feature is broken" to whoever opens it.
	if len(doc.Pages) == 0 {
		panic("seeddata: builtin/pages.yaml decoded to zero pages — schema drift?")
	}
	for i := range doc.Pages {
		doc.Pages[i].Project = catalogueProject(doc.Pages[i].Description)
		for _, story := range Stories {
			if doc.Pages[i].Slug == "demo-"+story.Slug {
				b, _ := json.Marshal(story)
				for j := range doc.Pages[i].Panels {
					if sample, ok := storySamples[story.Slug][doc.Pages[i].Panels[j].ID]; ok {
						doc.Pages[i].Panels[j].Demo = sample
					}
				}
				for j := range doc.Pages[i].Project.Files {
					f := &doc.Pages[i].Project.Files[j]
					if f.Path == "src/main.tsx" {
						f.Content = strings.ReplaceAll(f.Content, "__STORY_CONFIG__", string(b))
					}
				}
			}
		}
	}
	return append(doc.Pages, operationsPage(), livePage())
}
