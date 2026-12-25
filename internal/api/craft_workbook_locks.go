package api

import (
	"bytes"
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

// craftWorkbookLocksKnown: every protection in the workbook says plainly whether
// it is on. The engine writes into cells of a sheet where it does not.
func craftWorkbookLocksKnown(base []byte) (bool, error) {
	archive, parts, ok := craftWorkbookPartFiles(base)
	if !ok {
		return false, craftsession.ErrInvalidOutput
	}
	sheets, err := craftsession.WorkbookWorksheetParts(archive)
	if err != nil {
		return false, err
	}
	known := func(name, element, attribute string) (bool, error) {
		file := parts[name]
		if file == nil {
			return false, craftsession.ErrInvalidOutput
		}
		r, err := file.Open()
		if err != nil {
			return false, err
		}
		defer r.Close()
		raw, err := io.ReadAll(r)
		if err != nil {
			return false, err
		}
		if !bytes.Contains(raw, []byte(element)) {
			return true, nil // most workbooks have none, and a sheet can be long
		}
		for dec := xml.NewDecoder(bytes.NewReader(raw)); ; {
			token, err := dec.Token()
			if err == io.EOF {
				return true, nil
			}
			if err != nil {
				return false, err
			}
			el, ok := token.(xml.StartElement)
			if !ok || el.Name.Local != element {
				continue
			}
			for _, a := range el.Attr {
				if a.Name == (xml.Name{Local: attribute}) && !sheetproof.Known(a.Value) {
					return false, nil
				}
			}
		}
	}
	if ok, err := known("xl/workbook.xml", "workbookProtection", "lockStructure"); !ok || err != nil {
		return false, err
	}
	for name := range sheets {
		if ok, err := known(name, "sheetProtection", "sheet"); !ok || err != nil {
			return false, err
		}
	}
	return true, nil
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
