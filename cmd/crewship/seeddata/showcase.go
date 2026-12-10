package seeddata

import "embed"

// The showcase is the part of the demo that is opened rather than read about:
// native Word and Sheet documents, a Slides deck, a dashboard with data, two
// interactive artifacts and a Design canvas. Every file is authored outside Go
// (see showcase/README.md for how each one was produced) and posted verbatim;
// the server is what judges the bytes.
//
//go:embed showcase/word/*.json showcase/sheet/*.xlsx showcase/file/*.pdf showcase/file/*.dxf showcase/file/*.figcraft showcase/art/*.json showcase/mirror
var showcaseFS embed.FS

// ShowcaseFile returns one embedded showcase file. Panics on a missing path:
// the files ship inside the binary, so a missing one is a build-time mistake,
// and TestShowcaseCatalogue_FilesExist catches it before a seed does.
func ShowcaseFile(path string) []byte {
	data, err := showcaseFS.ReadFile("showcase/" + path)
	if err != nil {
		panic("missing showcase file: " + path)
	}
	return data
}

// ShowcaseCraftDef is one native Craft document: an empty Page initialized
// with native WordCraft, GridCraft or file-application (PDF, CAD, FigCraft) bytes.
type ShowcaseCraftDef struct {
	Slug        string
	Name        string
	Application string // "wordcraft", "gridcraft", "pdfcraft", "cadcraft" or "figcraft"
	File        string
}

// ShowcaseDataDef is one data batch written into a dashboard collection.
type ShowcaseDataDef struct {
	Collection string
	File       string
}

// ShowcaseArtifactDef is one multi-file artifact project (dashboard,
// interactive app or Slides deck) created from a complete manifest.
type ShowcaseArtifactDef struct {
	Slug string
	Name string
	File string
	// Kind names the capability the artifact needs, for the one-line skip
	// message when the server refuses it.
	Kind string
	Data []ShowcaseDataDef
}

// ShowcaseDesignDef is one Design canvas built from a list of operations and
// retained as a snapshot.
type ShowcaseDesignDef struct {
	Slug string
	Name string
	File string
}

// ShowcaseFeatureFlags are turned on for the seeded workspace so every surface
// the showcase fills is also visible.
var ShowcaseFeatureFlags = []string{
	"artifact_projects", "artifact_slides", "artifact_interactive",
	"artifact_dashboard_data", "artifacts_design", "gridcraft_editor",
	"craft_version_history",
}

// ShowcaseFeatureFlagsCreateFirst may have no instance-wide definition on a
// fresh install, so the seed creates them before enabling them.
var ShowcaseFeatureFlagsCreateFirst = []string{"craft_version_history"}

// ShowcaseCrafts are the native documents, in the order the seed creates them.
var ShowcaseCrafts = []ShowcaseCraftDef{
	{"obchodni-nabidka", "Sales proposal – Acme Company", "wordcraft", "word/01-nabidka.json"},
	{"zapis-z-porady", "Leadership meeting minutes, November 7", "wordcraft", "word/02-zapis-z-porady.json"},
	{"shrnuti-smlouvy", "Service agreement summary", "wordcraft", "word/03-shrnuti-smlouvy.json"},
	{"playbook-onboarding", "Sales onboarding: the first week", "wordcraft", "word/04-playbook-onboarding.json"},
	{"cenova-nabidka", "Price quote (estimate)", "gridcraft", "sheet/nabidka.xlsx"},
	{"rozpocet-2027", "2027 budget", "gridcraft", "sheet/rozpocet.xlsx"},
	{"pipeline-q4", "Q4 sales pipeline", "gridcraft", "sheet/pipeline.xlsx"},
	// File applications: each file is copied unchanged from its upstream
	// examples (showcase/file/SOURCE.md) and becomes version 1 as it is.
	{"formular-smlouvy", "Form: agreement application", "pdfcraft", "file/smlouva-formular.pdf"},
	{"pudorys-bytu", "Apartment floor plan", "cadcraft", "file/pudorys-bytu.dxf"},
	{"navrh-aplikace", "Design: weather and vectors", "figcraft", "file/navrh-aplikace.figcraft"},
}

// ShowcaseArtifacts are the artifact projects, in creation order.
var ShowcaseArtifacts = []ShowcaseArtifactDef{
	{Slug: "obchod-dashboard", Name: "Sales dashboard: Q4 2026", File: "art/m-dash.json", Kind: "dashboard",
		Data: []ShowcaseDataDef{{Collection: "pipeline", File: "art/data-pipeline.json"}}},
	{Slug: "hlasovani-akce", Name: "Poll: holiday event", File: "art/m-poll.json", Kind: "interactive",
		Data: []ShowcaseDataDef{{Collection: "votes", File: "art/data-votes.json"}}},
	{Slug: "kalkulacka-roi", Name: "Return on investment calculator", File: "art/m-roi.json", Kind: "interactive"},
	{Slug: "prodejni-prezentace", Name: "Presentation: Crewship for your business", File: "art/m-deck.json", Kind: "slides"},
}

// ShowcaseDesigns are the Design canvases.
var ShowcaseDesigns = []ShowcaseDesignDef{
	{Slug: "landing-page", Name: "Crewship landing page design", File: "art/design-landing.json"},
}
