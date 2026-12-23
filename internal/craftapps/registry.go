package craftapps

import "strings"

// Storage formats of a Craft application's documents. Word keeps its native
// JSON model; Sheet keeps the xlsx/xlsm workbook itself; a file application
// keeps its own native file (a PDF, a DXF drawing, a FigCraft file, a PowerPoint file) as each
// version, byte for byte, and its editor speaks the upstream craft-web-host
// contract through Crewship's private port.
const (
	FormatNative   = "native"
	FormatWorkbook = "workbook"
	FormatFile     = "file"
)

// FileKind is one file type a file application opens and saves.
type FileKind struct {
	// Extension without the dot, lower case.
	Extension string
	MediaType string
	// Magic is the prefix every file of this kind starts with; empty when the
	// kind has none (text formats). Detect then checks the content shape.
	Magic string
	// MainType is the content type of the main part of an Office package
	// (.pptx), which its magic cannot tell from any other ZIP.
	MainType string
}

// App is one bundled Craft application. The registry is the single list the
// policy, the component catalog, the document store, the API and the editor
// host derive their application ids from (PRD craft-apps-latest, P1).
type App struct {
	// ID is the upstream repository and package prefix: wordcraft, gridcraft.
	ID string
	// Label is the product name people see.
	Label string
	// Alias is the short name the CLI and the admin routes accept.
	Alias string
	// Format is how documents are stored: FormatNative, FormatWorkbook or FormatFile.
	Format string
	// Files are the file kinds a file application keeps, the first being the one
	// a new document is saved as. Empty for Word and Sheet.
	Files []FileKind
	// MemoryMiB is the engine's linear-memory cap for one run.
	MemoryMiB int
	// NoAgents: agents have no tools for this application yet; people edit it.
	NoAgents bool
}

// registry is ordered for display. Word and Sheet keep their ids and behaviour.
var registry = []App{
	{ID: Word, Label: "Word", Alias: "word", Format: FormatNative, MemoryMiB: 1024},
	{ID: Sheet, Label: "Sheet", Alias: "sheet", Format: FormatWorkbook, MemoryMiB: 2048},
	{ID: PDF, Label: "PDF", Alias: "pdf", Format: FormatFile, MemoryMiB: 1024,
		Files: []FileKind{{Extension: "pdf", MediaType: "application/pdf", Magic: "%PDF-"}}},
	{ID: CAD, Label: "CAD", Alias: "cad", Format: FormatFile, MemoryMiB: 1024,
		Files: []FileKind{{Extension: "dxf", MediaType: "image/vnd.dxf"}}},
	{ID: Fig, Label: "FigCraft", Alias: "fig", Format: FormatFile, MemoryMiB: 1024,
		Files: []FileKind{{Extension: "figcraft", MediaType: "application/vnd.figcraft", Magic: "PK\x03\x04"}}},
	{ID: Deck, Label: "Presentation", Alias: "presentation", Format: FormatFile, MemoryMiB: 1024, NoAgents: true,
		Files: []FileKind{{Extension: "pptx", MediaType: "application/vnd.openxmlformats-officedocument.presentationml.presentation", Magic: "PK\x03\x04",
			MainType: "application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"}}},
}

// Ids of the file applications.
const (
	PDF = "pdfcraft"
	CAD = "cadcraft"
	Fig = "figcraft"
	// Deck is DeckCraft. No package of it is released yet, so it reports
	// component_missing until a release pins one.
	Deck = "deckcraft"
)

// Apps lists the bundled applications in display order. The slice is a copy.
func Apps() []App { return append([]App(nil), registry...) }

// Lookup returns the application with id, or false.
func Lookup(id string) (App, bool) {
	for _, a := range registry {
		if a.ID == id {
			return a, true
		}
	}
	return App{}, false
}

// ByAlias resolves an application id or its short alias (word, sheet, pdf …).
func ByAlias(name string) (App, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, a := range registry {
		if a.ID == name || a.Alias == name {
			return a, true
		}
	}
	return App{}, false
}

// IsFileApp reports whether id is a registered file application.
func IsFileApp(id string) bool {
	a, ok := Lookup(id)
	return ok && a.Format == FormatFile
}

// FileKindOf is the kind of a file application whose extension matches name's,
// or the application's first kind when name has no known extension.
func (a App) FileKindOf(name string) (FileKind, bool) {
	if len(a.Files) == 0 {
		return FileKind{}, false
	}
	lower := strings.ToLower(name)
	for _, k := range a.Files {
		if strings.HasSuffix(lower, "."+k.Extension) {
			return k, true
		}
	}
	return a.Files[0], true
}

// ids are the application ids in display order.
func ids() []string {
	out := make([]string, 0, len(registry))
	for _, a := range registry {
		out = append(out, a.ID)
	}
	return out
}
