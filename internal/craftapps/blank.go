package craftapps

import (
	"embed"
)

// The empty document of each application, as its own file, for a document an
// agent creates without a source file. scripts/make-blank-documents.py writes
// them.
//
//go:embed blank/blank.*
var blankFiles embed.FS

var blankNames = map[string]string{
	Sheet: "blank.xlsx", Word: "blank.docx", PDF: "blank.pdf",
	CAD: "blank.dxf", Fig: "blank.figcraft", Deck: "blank.pptx",
}

// Blank is application's empty document and its file name; ok is false for an
// application that has none.
func Blank(application string) (name string, data []byte, ok bool) {
	name, ok = blankNames[application]
	if !ok {
		return "", nil, false
	}
	data, err := blankFiles.ReadFile("blank/" + name)
	return name, data, err == nil && len(data) > 0
}
