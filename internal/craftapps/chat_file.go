package craftapps

import (
	"path/filepath"
	"strings"
)

// ChatFileApplication selects the editor for an uploaded chat file.
func ChatFileApplication(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".xlsx", ".xlsm":
		return Sheet
	case ".docx", ".doc":
		return Word
	case ".pdf":
		return PDF
	case ".dxf":
		return CAD
	case ".figcraft":
		return Fig
	case ".pptx":
		return Deck
	}
	return ""
}
