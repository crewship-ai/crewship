package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"path"
	"regexp"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

// PROTOTYPE (variant C2, docs: dev2/harbor4-port/ARCHITEKTURA-craft-nastroje.md). Not wired
// into any request path yet. The GridCraft MCP pilot would call it for the snapshot of the
// official insert_chart tool, which the engine writes into the stored package
// (package_edit::write_package_edits with Allow::CHARTS) instead of writing the workbook again.
//
// The host does not trust the engine and does not read the chart. It proves only what needs
// no understanding of the parts' content: every base part is in the candidate, byte for byte,
// except three, and those three are the base with exactly one insertion each:
//   - one worksheet gets one <drawing r:id="…"/> element, at the worksheet's top level;
//   - that sheet's relationships get one internal drawing relationship with that id (or a new
//     relationships part holds only it);
//   - [Content_Types].xml gets one Override per added drawing and chart part.
// The candidate adds only drawing, chart and relationship parts, reachable from that one
// sheet, with no external targets. Anything else is refused: no cell, style, name or other
// part can change in the same step.

var (
	craftChartAddDrawingPart = regexp.MustCompile(`^xl/drawings/drawing[0-9]+\.xml$`)
	craftChartAddChartPart   = regexp.MustCompile(`^xl/charts/chart[0-9]+\.xml$`)
	craftChartAddDrawingRels = regexp.MustCompile(`^xl/drawings/_rels/(drawing[0-9]+\.xml)\.rels$`)
	craftChartAddElement     = regexp.MustCompile(`^<drawing (?:xmlns:r="http://schemas\.openxmlformats\.org/officeDocument/2006/relationships" )?r:id="(rId[0-9]+)"/>$`)
	// Top-level worksheet elements that follow <drawing> in CT_Worksheet.
	craftChartAddAfterDrawing = []string{"<legacyDrawing", "<legacyDrawingHF", "<drawingHF", "<picture", "<oleObjects",
		"<controls", "<webPublishItems", "<tableParts", "<extLst", "</worksheet>"}
)

const (
	craftRelDrawing = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/drawing"
	craftRelChart   = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/chart"
	craftCTDrawing  = "application/vnd.openxmlformats-officedocument.drawing+xml"
	craftCTChart    = "application/vnd.openxmlformats-officedocument.drawingml.chart+xml"
)

// craftInsertion returns what candidate inserts into base at one place, and that place (an
// offset in base), moved left so the insertion starts with '<'. ok is false for anything but
// a single insertion.
func craftInsertion(base, candidate []byte) (inserted []byte, at int, ok bool) {
	n := len(candidate) - len(base)
	if n <= 0 {
		return nil, 0, false
	}
	p := 0
	for p < len(base) && base[p] == candidate[p] {
		p++
	}
	if !bytes.Equal(base[p:], candidate[p+n:]) {
		return nil, 0, false
	}
	for p > 0 && candidate[p] != '<' && base[p-1] == candidate[p-1+n] {
		p--
	}
	return candidate[p : p+n], p, true
}

type craftRel struct {
	ID         string `xml:"Id,attr"`
	Type       string `xml:"Type,attr"`
	Target     string `xml:"Target,attr"`
	TargetMode string `xml:"TargetMode,attr"`
}

// craftRelsOnly parses a sequence of <Relationship/> elements and nothing else.
func craftRelsOnly(b []byte) ([]craftRel, bool) {
	var out []craftRel
	d := xml.NewDecoder(bytes.NewReader(b))
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return out, len(out) > 0
		}
		if err != nil {
			return nil, false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local != "Relationship" {
				return nil, false
			}
			var r craftRel
			if d.DecodeElement(&r, &t) != nil {
				return nil, false
			}
			out = append(out, r)
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 {
				return nil, false
			}
		default:
			return nil, false
		}
	}
}

type craftOverride struct {
	PartName    string `xml:"PartName,attr"`
	ContentType string `xml:"ContentType,attr"`
}

func craftOverridesOnly(b []byte) ([]craftOverride, bool) {
	var out []craftOverride
	d := xml.NewDecoder(bytes.NewReader(b))
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return out, len(out) > 0
		}
		if err != nil {
			return nil, false
		}
		t, ok := tok.(xml.StartElement)
		if !ok || t.Name.Local != "Override" {
			return nil, false
		}
		var o craftOverride
		if d.DecodeElement(&o, &t) != nil {
			return nil, false
		}
		out = append(out, o)
	}
}

// craftRelsDocument parses a whole relationships part.
func craftRelsDocument(b []byte) ([]craftRel, bool) {
	var doc struct {
		XMLName xml.Name   `xml:"Relationships"`
		Rels    []craftRel `xml:"Relationship"`
	}
	if xml.Unmarshal(b, &doc) != nil {
		return nil, false
	}
	return doc.Rels, true
}

func craftReadPart(files map[string]*zip.File, name string) ([]byte, bool) {
	f := files[name]
	if f == nil {
		return nil, false
	}
	r, err := f.Open()
	if err != nil {
		return nil, false
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return b, err == nil
}

// craftWorkbookChartAddLost returns nil when the host may store candidate as the next version
// of base for the official insert_chart tool.
func craftWorkbookChartAddLost(ctx context.Context, base, candidate []byte) []craftsession.FidelityPart {
	refuse := func(check string) []craftsession.FidelityPart {
		return []craftsession.FidelityPart{{Code: "chart_add", Count: 1, Part: "package", Element: "part", Check: check}}
	}
	if craftWorkbookValidate(ctx, candidate) != nil {
		return refuse("package")
	}
	baseZip, before, ok := craftWorkbookPartFiles(base)
	if !ok {
		return refuse("package")
	}
	_, after, ok := craftWorkbookPartFilesChecked(candidate, true)
	if !ok {
		return refuse("package")
	}
	sheets, err := craftsession.WorkbookWorksheetParts(baseZip)
	if err != nil {
		return refuse("package")
	}
	read := func(files map[string]*zip.File, name string) []byte {
		b, _ := craftReadPart(files, name)
		return b
	}

	var sheetPart, rid string
	var overrides []craftOverride
	var newRels []craftRel
	sheetRels := ""
	for name := range before {
		if after[name] == nil {
			return refuse("part_removed")
		}
		old, nu := read(before, name), read(after, name)
		if old == nil || nu == nil {
			return refuse("package")
		}
		if bytes.Equal(old, nu) {
			continue
		}
		inserted, at, ok := craftInsertion(old, nu)
		if !ok {
			return refuse("part_changed")
		}
		switch {
		case name == craftContentTypesPart:
			if !bytes.HasPrefix(old[at:], []byte("</Types>")) {
				return refuse("content_types")
			}
			if overrides, ok = craftOverridesOnly(inserted); !ok {
				return refuse("content_types")
			}
		case sheets[name] != "":
			m := craftChartAddElement.FindSubmatch(inserted)
			if m == nil || sheetPart != "" || bytes.Contains(old, []byte("<drawing ")) {
				return refuse("worksheet")
			}
			top := false
			for _, next := range craftChartAddAfterDrawing {
				top = top || bytes.HasPrefix(old[at:], []byte(next))
			}
			if !top {
				return refuse("worksheet")
			}
			sheetPart, rid = name, string(m[1])
		case strings.HasPrefix(name, "xl/worksheets/_rels/") && sheetRels == "":
			if !bytes.HasPrefix(old[at:], []byte("</Relationships>")) {
				return refuse("relationships")
			}
			if newRels, ok = craftRelsOnly(inserted); !ok || len(newRels) != 1 {
				return refuse("relationships")
			}
			sheetRels = name
		default:
			return refuse("part_changed")
		}
	}
	if sheetPart == "" {
		return refuse("worksheet")
	}
	wantRels := path.Join(path.Dir(sheetPart), "_rels", path.Base(sheetPart)+".rels")

	added := map[string]bool{}
	var drawings, charts []string
	for name := range after {
		if before[name] != nil {
			continue
		}
		added[name] = true
		switch {
		case craftChartAddDrawingPart.MatchString(name):
			drawings = append(drawings, name)
		case craftChartAddChartPart.MatchString(name):
			charts = append(charts, name)
		case craftChartAddDrawingRels.MatchString(name):
		case name == wantRels && sheetRels == "":
			rels, ok := craftRelsDocument(read(after, name))
			if !ok || len(rels) != 1 {
				return refuse("relationships")
			}
			newRels, sheetRels = rels, name
		default:
			return refuse("part_added")
		}
	}
	if sheetRels != wantRels || len(newRels) != 1 || len(drawings) != 1 || len(charts) == 0 {
		return refuse("relationships")
	}
	rel := newRels[0]
	drawing := drawings[0]
	if rel.ID != rid || rel.Type != craftRelDrawing || rel.TargetMode != "" || path.Join(path.Dir(sheetPart), rel.Target) != drawing {
		return refuse("relationships")
	}
	drawingRels, ok := craftRelsDocument(read(after, path.Join(path.Dir(drawing), "_rels", path.Base(drawing)+".rels")))
	if !ok || len(drawingRels) != len(charts) || len(added) != 2+len(charts)+boolInt(before[wantRels] == nil) {
		return refuse("relationships")
	}
	reached := map[string]bool{}
	for _, r := range drawingRels {
		target := path.Join(path.Dir(drawing), r.Target)
		if strings.HasPrefix(r.Target, "/") {
			target = strings.TrimPrefix(r.Target, "/")
		}
		if r.Type != craftRelChart || r.TargetMode != "" || !craftChartAddChartPart.MatchString(target) || !added[target] || reached[target] {
			return refuse("relationships")
		}
		reached[target] = true
	}
	declared := map[string]string{}
	for _, o := range overrides {
		declared[strings.TrimPrefix(o.PartName, "/")] = o.ContentType
	}
	if len(declared) != 1+len(charts) || declared[drawing] != craftCTDrawing {
		return refuse("content_types")
	}
	for _, c := range charts {
		if declared[c] != craftCTChart {
			return refuse("content_types")
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

var craftChartCache = regexp.MustCompile(`(?s)<([A-Za-z0-9_]+:)?(numCache|strCache)>.*?</([A-Za-z0-9_]+:)?(numCache|strCache)>`)

// craftChartCachesOnly: a chart part whose only change is inside its cached points
// (numCache/strCache), which the engine rewrites when cells the chart reads change. Whether
// the cached values are right is the engine's job; the host proves only that nothing else in
// the chart changed.
func craftChartCachesOnly(name string, old, nu []byte) bool {
	if !craftChartAddChartPart.MatchString(name) {
		return false
	}
	strip := func(b []byte) []byte { return craftChartCache.ReplaceAll(b, nil) }
	return bytes.Equal(strip(old), strip(nu))
}
