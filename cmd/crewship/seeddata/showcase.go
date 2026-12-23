package seeddata

import (
	"embed"
	"io/fs"
	"strings"
)

// The showcase is the part of the demo that is opened rather than read about:
// Apps with data, native Word and Sheet documents, PDF files, CAD drawings,
// FigCraft designs and presentations, for Crewship itself and for six lines of
// work. Every file is authored outside Go (see
// showcase/README.md for how each one was produced) and posted verbatim; the
// server is what judges the bytes.
//
//go:embed showcase/app showcase/word/first-week.json showcase/word/how-to-share.json showcase/word/handover-protocol.json showcase/word/papers-request.json showcase/word/incident-report.json showcase/word/template-*.json showcase/sheet/*.xlsx showcase/file/*.pdf showcase/file/*.dxf showcase/file/*.figcraft showcase/file/*.pptx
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
// with native WordCraft, GridCraft or file-application (PDF, CAD, FigCraft, presentation) bytes.
type ShowcaseCraftDef struct {
	Slug        string
	Name        string
	Application string // "wordcraft", "gridcraft", "pdfcraft", "cadcraft", "figcraft" or "deckcraft"
	File        string
}

// ShowcaseAppDef is one App: app.json and dashboard.json are its first version,
// rows/<collection>.json its data, and every other file is attached to it.
type ShowcaseAppDef struct {
	Slug string
	Name string
	Dir  string
}

// ShowcaseApp is the content of one App, by path inside its folder.
type ShowcaseApp struct {
	Sources, Rows, Attached map[string][]byte
}

// Files reads the App's folder. It panics on a missing one, like ShowcaseFile.
func (d ShowcaseAppDef) Files() ShowcaseApp {
	app := ShowcaseApp{Sources: map[string][]byte{}, Rows: map[string][]byte{}, Attached: map[string][]byte{}}
	root := "showcase/" + d.Dir
	err := fs.WalkDir(showcaseFS, root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := showcaseFS.ReadFile(path)
		name := strings.TrimPrefix(path, root+"/")
		row, isRow := strings.CutPrefix(name, "rows/")
		switch {
		case isRow:
			app.Rows[strings.TrimSuffix(row, ".json")] = content
		case name == "app.json" || name == "dashboard.json":
			app.Sources[name] = content
		default:
			app.Attached[name] = content
		}
		return err
	})
	if err != nil {
		panic("missing showcase App: " + d.Dir)
	}
	return app
}

// ShowcaseFeatureFlags are turned on for the seeded workspace: what the
// samples need to be opened and changed.
var ShowcaseFeatureFlags = []string{
	"artifact_projects", "artifact_interactive", "artifact_dashboard_data",
	"gridcraft_editor", "craft_version_history",
}

// ShowcaseFeatureFlagsCreateFirst may have no instance-wide definition on a
// fresh install, so the seed creates them before enabling them.
var ShowcaseFeatureFlagsCreateFirst = []string{"craft_version_history"}

// ShowcaseCrafts are the native documents, in the order the seed creates them:
// the newest is the first in the library, so what introduces Crewship is last.
// Presentations are seeded only where the server has DeckCraft; no release
// includes it yet.
var ShowcaseCrafts = []ShowcaseCraftDef{
	// Templates
	{"template-weekly-report", "Template: weekly report", "wordcraft", "word/template-weekly-report.json"},
	{"template-meeting-notes", "Template: meeting notes", "wordcraft", "word/template-meeting-notes.json"},
	// An online shop
	{"margins-and-stock", "Margins and stock", "gridcraft", "sheet/margins-and-stock.xlsx"},
	{"spring-catalogue", "Spring catalogue", "pdfcraft", "file/spring-catalogue.pdf"},
	// IT services
	{"cloud-costs", "Cloud costs", "gridcraft", "sheet/cloud-costs.xlsx"},
	{"incident-report", "Incident: backup did not finish", "wordcraft", "word/incident-report.json"},
	{"it-quarter", "The quarter in IT", "deckcraft", "file/it-quarter.pptx"},
	// An agency
	{"campaign-budget", "Campaign budget", "gridcraft", "sheet/campaign-budget.xlsx"},
	{"spring-banners", "Spring banners", "figcraft", "file/spring-banners.figcraft"},
	{"campaign-pitch", "Spring at home: campaign pitch", "deckcraft", "file/campaign-pitch.pptx"},
	// Manufacturing
	{"quote-calculation", "Quote calculation", "gridcraft", "sheet/quote-calculation.xlsx"},
	{"bracket-quote", "Quote: motor bracket BR-120", "pdfcraft", "file/bracket-quote.pdf"},
	{"motor-bracket", "Motor bracket BR-120: drawing", "cadcraft", "file/motor-bracket.dxf"},
	// Accounting
	{"payment-matching", "Payment matching", "gridcraft", "sheet/payment-matching.xlsx"},
	{"papers-request", "Papers we still need", "wordcraft", "word/papers-request.json"},
	{"client-month-summary", "Month in numbers for a client", "pdfcraft", "file/client-month-summary.pdf"},
	// Jobs for a client
	{"handover-protocol", "Handover protocol", "wordcraft", "word/handover-protocol.json"},
	// Crewship
	{"how-to-share", "How to share your work", "wordcraft", "word/how-to-share.json"},
	{"first-week", "Your first week with Crewship", "wordcraft", "word/first-week.json"},
	{"crew-cost-plan", "Crew cost plan", "gridcraft", "sheet/crew-cost-plan.xlsx"},
	// The dataset's chat about a quote reads this workbook.
	{"cenova-nabidka", "Price quote (estimate)", "gridcraft", "sheet/nabidka.xlsx"},
	{"crewship-on-one-page", "Crewship on one page", "pdfcraft", "file/crewship-on-one-page.pdf"},
	{"harbour-office-plan", "Harbour office: floor plan", "cadcraft", "file/harbour-office.dxf"},
	{"crewship-on-your-phone", "Crewship on your phone", "figcraft", "file/crewship-on-your-phone.figcraft"},
	{"meet-crewship-presentation", "Meet Crewship: presentation", "deckcraft", "file/meet-crewship.pptx"},
}

// ShowcaseApps are the Apps, in creation order.
var ShowcaseApps = []ShowcaseAppDef{
	{"product-lamp", "Desk lamp", "app/product-lamp"},
	{"shop-morning", "Shop this morning", "app/shop-morning"},
	{"service-status", "Service status", "app/service-status"},
	{"client-report", "Client report", "app/client-report"},
	{"part-bracket", "Motor bracket BR-120", "app/part-bracket"},
	{"month-close", "Month close", "app/month-close"},
	{"app-blocks", "What an App can show", "app/app-blocks"},
	{"showroom", "3D showroom", "app/showroom"},
	{"crew-watch", "What the crew watches", "app/crew-watch"},
	{"harbour-office", "Harbour office", "app/harbour-office"},
	{"crew-at-work", "Crew at work", "app/crew-at-work"},
	{"crewship-explained", "Crewship, explained", "app/crewship-explained"},
	{"meet-crewship", "Meet Crewship", "app/meet-crewship"},
}
