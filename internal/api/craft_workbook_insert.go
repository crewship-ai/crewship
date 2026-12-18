package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

const craftBlankSheet = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData/></worksheet>`

// Verify a single blank worksheet independently of the editor. Existing worksheet
// parts, styles, caches and opaque extensions must remain byte-identical.
func craftBlankSheetAdded(before, after map[string]*zip.File) bool {
	if len(after) != len(before)+1 || craftWorkbookHasSignature(before, "xml_signatures") || craftWorkbookHasSignature(before, "vba_signature") {
		return false
	}
	const book = "xl/workbook.xml"
	for k, old := range before {
		if after[k] == nil {
			return false
		}
		switch k {
		case book, craftWorkbookRelsPart, craftContentTypesPart:
			if old.UncompressedSize64 > 8<<20 || after[k].UncompressedSize64 > 8<<20 {
				return false
			}
		default:
			a, e := craftWorkbookPartSum(old)
			b, f := craftWorkbookPartSum(after[k])
			if e != nil || f != nil || a != b {
				return false
			}
		}
	}
	src, ok := craftReadPart(before, book)
	if !ok {
		return false
	}
	dst, ok := craftReadPart(after, book)
	if !ok {
		return false
	}
	id, ok := craftInsertedSheetID(src, dst)
	if !ok {
		return false
	}
	path := "xl/worksheets/sheet" + id + ".xml"
	if before[path] != nil || after[path] == nil || after[path].UncompressedSize64 != uint64(len(craftBlankSheet)) {
		return false
	}
	data, ok := craftReadPart(after, path)
	if !ok || string(data) != craftBlankSheet {
		return false
	}
	appendOnly := func(part, end, unique, addition string) bool {
		old, ok := craftReadPart(before, part)
		if !ok || bytes.Contains(old, []byte(unique)) {
			return false
		}
		next, ok := craftReadPart(after, part)
		pos := bytes.LastIndex(old, []byte(end))
		return ok && pos >= 0 && len(bytes.TrimSpace(old[pos+len(end):])) == 0 && string(next) == string(old[:pos])+addition+string(old[pos:])
	}
	return appendOnly(craftWorkbookRelsPart, "</Relationships>", "rIdCrewSheet"+id, `<Relationship Id="rIdCrewSheet`+id+`" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet`+id+`.xml"/>`) &&
		appendOnly(craftContentTypesPart, "</Types>", path, `<Override PartName="/`+path+`" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`)
}

// Reconstruct the expected workbook XML from the original. Only positional
// indexes at or after the insertion move. Existing sheet IDs stay stable.
func craftInsertedSheetID(src, dst []byte) (string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(src))
	names := map[string]bool{}
	var positions []int
	maxID := 0
	inSheets := false
	for {
		pos := int(dec.InputOffset())
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", false
		}
		if end, ok := tok.(xml.EndElement); ok && end.Name.Local == "sheets" && inSheets {
			positions = append(positions, pos)
			inSheets = false
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch el.Name.Local {
		case "workbookProtection":
			return "", false
		case "sheets":
			if len(positions) != 0 || el.Name.Space != craftSpreadsheetNS {
				return "", false
			}
			inSheets = true
		case "sheet":
			if !inSheets || el.Name.Space != craftSpreadsheetNS {
				return "", false
			}
			positions = append(positions, pos)
			for _, a := range el.Attr {
				if a.Name.Local == "name" {
					names[strings.ToLower(a.Value)] = true
				}
				if a.Name.Local == "sheetId" {
					n, e := strconv.ParseUint(a.Value, 10, 31)
					if e != nil {
						return "", false
					}
					maxID = max(maxID, int(n))
				}
			}
		}
	}
	if len(positions) < 2 || len(names) != len(positions)-1 || maxID == 0 {
		return "", false
	}
	id := strconv.Itoa(maxID + 1)
	// Identify the new sheet from its canonical relationship, then prove its exact placement.
	candidate := xml.NewDecoder(bytes.NewReader(dst))
	at := -1
	index := 0
	var name string
	for {
		t, e := candidate.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", false
		}
		el, ok := t.(xml.StartElement)
		if !ok || el.Name.Local != "sheet" {
			continue
		}
		var n, r string
		for _, a := range el.Attr {
			switch a.Name.Local {
			case "name":
				n = a.Value
			case "id":
				if a.Name.Space == "http://schemas.openxmlformats.org/officeDocument/2006/relationships" {
					r = a.Value
				}
			}
		}
		if r == "rIdCrewSheet"+id {
			if at >= 0 {
				return "", false
			}
			at = index
			name = n
		}
		index++
	}
	if at < 0 || index != len(positions) || strings.TrimSpace(name) == "" || names[strings.ToLower(name)] || len(utf16.Encode([]rune(name))) > 31 || strings.ContainsAny(name, "[]:*?/\\<>&\"'") || strings.Contains(name, "_x") {
		return "", false
	}
	dec = xml.NewDecoder(bytes.NewReader(src))
	var out bytes.Buffer
	last := 0
	for {
		pos := int(dec.InputOffset())
		t, e := dec.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", false
		}
		if pos == positions[at] && last != pos {
			out.Write(src[last:pos])
			last = pos
			fmt.Fprintf(&out, `<sheet name="%s" sheetId="%s" r:id="rIdCrewSheet%s"/>`, name, id, id)
		}
		el, ok := t.(xml.StartElement)
		if !ok {
			continue
		}
		for _, a := range el.Attr {
			k := a.Name.Local
			if a.Name.Space != "" || k != "localSheetId" && k != "activeTab" && k != "firstSheet" {
				continue
			}
			v, err := strconv.ParseUint(a.Value, 10, 31)
			if err != nil {
				return "", false
			}
			if int(v) < at {
				continue
			}
			old := " " + k + "=\"" + a.Value + "\""
			off := bytes.Index(src[pos:dec.InputOffset()], []byte(old))
			if off < 0 || pos+off < last {
				return "", false
			}
			out.Write(src[last : pos+off])
			fmt.Fprintf(&out, " %s=\"%d\"", k, v+1)
			last = pos + off + len(old)
		}
	}
	out.Write(src[last:])
	return id, bytes.Equal(out.Bytes(), dst)
}

func craftWorkbookSheetAddLost(_ context.Context, base, candidate []byte) []craftsession.FidelityPart {
	_, before, ok := craftWorkbookPartFiles(base)
	_, after, valid := craftWorkbookPartFiles(candidate)
	if ok && valid && craftBlankSheetAdded(before, after) {
		return nil
	}
	return []craftsession.FidelityPart{{Code: "package_edit", Count: 1}}
}
