package api

import (
	"encoding/xml"
	"io"

	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// What a refusal for a lock tells the agent, by the engine class of its change.
var craftWorkbookLockWhy = map[string]string{
	"add_charts": "The sheet is protected and its protection locks objects, so no chart can be added to it.",
	"columns":    "The sheet is protected and its protection locks column widths.",
	"rows":       "The sheet is protected and its protection locks row heights.",
	"edit":       "The workbook is protected and its protection forbids this change.",
	"sheets":     "The structure of the workbook is protected, so no sheet can be added to it.",
}

// craftWorkbookLocked says which lock of the workbook a structural change would
// break: a key of craftWorkbookLockWhy, or "" when nothing forbids it. The
// engine does not check every lock itself. kind is the footprint's.
func craftWorkbookLocked(base []byte, engineClass, kind, sheet string) (string, error) {
	var part, element, attribute, lock string
	// Without its attribute a protected sheet locks columns and rows, but not
	// objects (ECMA-376 part 1, 18.3.1.85).
	missing := false
	switch {
	case engineClass == "sheets":
		part, element, attribute, lock = "xl/workbook.xml", "workbookProtection", "lockStructure", "sheets"
	case engineClass == "add_charts":
		element, attribute, lock = "sheetProtection", "objects", "add_charts"
	case engineClass == "lines" && kind == "columns":
		element, attribute, lock, missing = "sheetProtection", "formatColumns", "columns", true
	case engineClass == "lines" && kind == "rows":
		element, attribute, lock, missing = "sheetProtection", "formatRows", "rows", true
	default:
		return "", craftsession.ErrInvalidOutput
	}
	archive, parts, ok := craftWorkbookPartFiles(base)
	if !ok {
		return "", craftsession.ErrInvalidOutput
	}
	if part == "" {
		sheets, err := craftsession.WorkbookWorksheetParts(archive)
		if err != nil {
			return "", err
		}
		for name, title := range sheets {
			if title == sheet {
				part = name
			}
		}
	}
	file := parts[part]
	if file == nil {
		return "", craftsession.ErrInvalidOutput
	}
	r, err := file.Open()
	if err != nil {
		return "", err
	}
	defer r.Close()
	dec := xml.NewDecoder(r)
	for {
		token, err := dec.Token()
		if err == io.EOF {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		el, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if el.Name.Local == "sheetData" {
			// The protection follows the cells, whose content is of no interest.
			if err := dec.Skip(); err != nil {
				return "", err
			}
			continue
		}
		if el.Name.Local != element {
			continue
		}
		set := func(name string, missing bool) bool {
			for _, a := range el.Attr {
				if a.Name == (xml.Name{Local: name}) {
					return !sheetproof.Off(a.Value)
				}
			}
			return missing
		}
		if element == "sheetProtection" && !set("sheet", false) || !set(attribute, missing) {
			return "", nil
		}
		return lock, nil
	}
}
