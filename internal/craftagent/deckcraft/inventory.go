package deckcraft

import (
	"context"
	"encoding/xml"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// kind is what a fact is about, in the words a person is told.
type kind struct{ one, many string }

var (
	kindSlide      = kind{"slide", "slides"}
	kindHidden     = kind{"“hide slide” setting", "“hide slide” settings"}
	kindLayout     = kind{"slide layout", "slide layouts"}
	kindText       = kind{"text", "texts"}
	kindNotes      = kind{"speaker note", "speaker notes"}
	kindNotesLink  = kind{"link in speaker notes", "links in speaker notes"}
	kindNotesExtra = kind{"extra object on a notes page", "extra objects on notes pages"}
	kindField      = kind{"automatic field (date, slide number)", "automatic fields (date, slide number)"}
	kindObject     = kind{"object", "objects"}
	kindInk        = kind{"ink drawing", "ink drawings"}
	kindAlt        = kind{"picture description", "picture descriptions"}
	kindPicture    = kind{"picture", "pictures"}
	kindVector     = kind{"vector (SVG) version of a picture", "vector (SVG) versions of pictures"}
	kindMedia      = kind{"video or sound", "videos or sounds"}
	kindTable      = kind{"table layout (rows, columns, merged cells)", "table layouts (rows, columns, merged cells)"}
	kindChart      = kind{"chart's data", "charts' data"}
	kindWorkbook   = kind{"workbook behind a chart", "workbooks behind charts"}
	kindDiagram    = kind{"SmartArt diagram", "SmartArt diagrams"}
	kindEmbedded   = kind{"embedded file", "embedded files"}
	kindEquation   = kind{"equation", "equations"}
	kindLink       = kind{"link or action", "links or actions"}
	kindComment    = kind{"comment", "comments"}
	kindTransition = kind{"transition", "transitions"}
	kindAnimation  = kind{"animation", "animations"}
	kindSection    = kind{"section", "sections"}
	kindShow       = kind{"custom show", "custom shows"}
	kindSize       = kind{"slide size", "slide sizes"}
	kindFont       = kind{"embedded font", "embedded fonts"}
	kindProperty   = kind{"document property of your organization", "document properties of your organization"}
	kindLabel      = kind{"sensitivity label", "sensitivity labels"}
	kindSignature  = kind{"digital signature", "digital signatures"}
	kindProtection = kind{"password against editing", "passwords against editing"}
	kindHandout    = kind{"handout template", "handout templates"}
	kindNotesPage  = kind{"notes page template", "notes page templates"}
	kindData       = kind{"attached document data", "attached document data"}
	kindOther      = kind{"part Crewship does not know", "parts Crewship does not know"}
)

// fact is one thing the presentation holds. Value tells it from others of its kind and never leaves this
// package: it can be the text of a slide.
type fact struct {
	kind  kind
	value string
}

type facts map[fact]int

// inventory is what a presentation holds: about itself with its masters and layouts, and slide by slide.
type inventory struct {
	whole  facts
	slides []facts
	links  []map[int]int // of each slide: how many links go to which slide, from 0
	// objects are the places of each slide's objects by their id. Animations name the place, so it does not
	// matter when a writer numbers objects anew.
	objects []map[int64]int
	signed  bool
	tables  [][]table        // of each slide, in its order
	masters []string         // of each slide: the part of its master
	themes  map[string]theme // by the master's part
}

// inspecting bounds how many presentations are read at once: a large one takes much memory for its size in
// the file, and the engine's own limits do not count this.
// One workspace has one place, so it cannot keep the others waiting.
var (
	inspecting = make(chan struct{}, 2)
	ofOne      = places{by: map[string]*place{}}
)

type places struct {
	mu sync.Mutex
	by map[string]*place
}

type place struct {
	free  chan struct{}
	users int // that hold it or wait for it
}

// take waits for the workspace's place and returns what gives it back.
func (p *places) take(ctx context.Context, workspace string) (func(), error) {
	p.mu.Lock()
	mine := p.by[workspace]
	if mine == nil {
		mine = &place{free: make(chan struct{}, 1)}
		p.by[workspace] = mine
	}
	mine.users++
	p.mu.Unlock()
	leave := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if mine.users--; mine.users == 0 {
			delete(p.by, workspace)
		}
	}
	select {
	case mine.free <- struct{}{}:
		return func() { <-mine.free; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

type workspaceKey struct{}

// forWorkspace names whose presentation is read.
func forWorkspace(ctx context.Context, doc craftagent.Document) context.Context {
	return context.WithValue(ctx, workspaceKey{}, doc.WorkspaceID)
}

func inspect(ctx context.Context, raw []byte) (*inventory, error) {
	if workspace, ok := ctx.Value(workspaceKey{}).(string); ok {
		leave, err := ofOne.take(ctx, workspace)
		if err != nil {
			return nil, err
		}
		defer leave()
	}
	select {
	case inspecting <- struct{}{}:
		defer func() { <-inspecting }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	p, err := openPackage(ctx, raw)
	if err != nil {
		return nil, err
	}
	root, err := p.relations("")
	if err != nil {
		return nil, err
	}
	main := ""
	inv := &inventory{whole: facts{}}
	for _, r := range sorted(root) {
		if r.External {
			continue
		}
		switch r.Kind {
		case "officeDocument":
			main = r.Target
		case "core-properties", "extended-properties", "thumbnail": // every program writes its own
		case "custom-properties":
			err = p.properties(inv.whole, r.Target)
		case "classificationlabels":
			err = p.labels(inv.whole, r.Target)
		case "origin": // of digital signatures
			inv.signed = true
			err = p.add(inv.whole, kindSignature, "")
		default:
			err = p.add(inv.whole, kindOther, r.Kind)
		}
		if errors.Is(err, errUnreadable) {
			// The slides do not depend on it: a part that is missing or broken is one Crewship does not know.
			err = p.add(inv.whole, kindOther, r.Kind)
		}
		if err != nil {
			return nil, err
		}
	}
	rels, err := p.relations(main)
	if err != nil {
		return nil, err
	}
	var slides []string
	seen := map[string]bool{}
	section, show := false, false
	err = p.each(main, func(tok xml.Token, _ int) error {
		el, ok := tok.(xml.StartElement)
		if !ok {
			if end, ok := tok.(xml.EndElement); ok {
				switch end.Name.Local {
				case "sectionLst":
					section = false
				case "custShowLst":
					show = false
				}
			}
			return nil
		}
		switch el.Name.Local {
		case "sldId":
			if section || show { // the section's own list of the same slides
				return nil
			}
			r, ok := rels[relationID(el)]
			if !ok || r.External || r.Kind != "slide" || seen[strings.ToLower(r.Target)] {
				return errUnreadable
			}
			if len(slides) >= maxSlides {
				return errTooMuch
			}
			seen[strings.ToLower(r.Target)] = true
			slides = append(slides, r.Target)
		case "sldSz":
			return p.add(inv.whole, kindSize, attr(el, "cx")+"x"+attr(el, "cy"))
		case "sectionLst":
			section = true
		case "section":
			return p.add(inv.whole, kindSection, attr(el, "name"))
		case "custShowLst":
			show = true
		case "custShow":
			return p.add(inv.whole, kindShow, attr(el, "name"))
		case "modifyVerifier":
			return p.add(inv.whole, kindProtection, "")
		case "embeddedFont":
			return p.add(inv.whole, kindFont, "")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Masters with their layouts, and data other programs keep in the file.
	names, masterOf := map[string]string{}, map[string]string{}
	inv.themes = map[string]theme{}
	for _, r := range sorted(rels) {
		switch {
		case r.External:
		case r.Kind == "slideMaster":
			if err := p.part(inv.whole, r.Target, false, names); err != nil {
				return nil, err
			}
			under, err := p.relations(r.Target)
			if err != nil {
				return nil, err
			}
			for _, l := range sorted(under) {
				if l.Kind == "theme" && !l.External {
					t, err := p.theme(l.Target)
					if err != nil && !errors.Is(err, errUnreadable) {
						return nil, err
					}
					inv.themes[r.Target] = t
				}
				if l.Kind == "slideLayout" && !l.External {
					masterOf[strings.ToLower(l.Target)] = r.Target
				}
				if l.Kind != "slideLayout" || l.External || seen[strings.ToLower(l.Target)] {
					continue
				}
				seen[strings.ToLower(l.Target)] = true
				if err := p.part(inv.whole, l.Target, false, names); err != nil {
					return nil, err
				}
				if err := p.add(inv.whole, kindLayout, names[strings.ToLower(l.Target)]); err != nil {
					return nil, err
				}
			}
		case r.Kind == "customXml":
			if err := p.addPart(inv.whole, kindData, r.Target); err != nil {
				return nil, err
			}
		case r.Kind == "handoutMaster":
			if err := p.add(inv.whole, kindHandout, ""); err != nil {
				return nil, err
			}
		case r.Kind == "notesMaster":
			if err := p.add(inv.whole, kindNotesPage, ""); err != nil {
				return nil, err
			}
		case !quietRelations[r.Kind]:
			if err := p.add(inv.whole, kindOther, r.Kind); err != nil {
				return nil, err
			}
		}
	}
	number := map[string]int{}
	for i, s := range slides {
		number[strings.ToLower(s)] = i
	}
	for _, s := range slides {
		f := facts{}
		p.links, p.objects, p.tables, p.layout = map[string]int{}, map[int64]int{}, nil, ""
		if err := p.slide(f, s, names); err != nil {
			return nil, err
		}
		links := map[int]int{}
		for target, n := range p.links {
			if i, ok := number[target]; ok {
				links[i] = n
			}
		}
		inv.slides, inv.links = append(inv.slides, f), append(inv.links, links)
		inv.objects = append(inv.objects, p.objects)
		inv.tables = append(inv.tables, p.tables)
		inv.masters = append(inv.masters, masterOf[strings.ToLower(p.layout)])
	}
	return inv, nil
}

// quietRelations of the presentation are read elsewhere, or hold how things look and who works on them.
var quietRelations = map[string]bool{"slide": true, "theme": true, "presProps": true, "viewProps": true, "tableStyles": true, "commentAuthors": true, "authors": true, "font": true, "tags": true, "printerSettings": true, "revisionInfo": true, "changesInfo": true}

// knownRelations of a slide, a layout, a master or a notes page are counted by what refers to them, or are
// what quietRelations are. Any other is a part Crewship does not know.
var knownRelations = map[string]bool{"slide": true, "slideLayout": true, "slideMaster": true, "notesSlide": true, "notesMaster": true, "theme": true, "themeOverride": true, "comments": true, "tags": true, "vmlDrawing": true, "hyperlink": true, "image": true, "media": true, "video": true, "audio": true, "chart": true, "chartEx": true, "diagramData": true, "diagramLayout": true, "diagramQuickStyle": true, "diagramColors": true, "diagramDrawing": true, "oleObject": true, "package": true, "control": true}

// properties are what an organization adds to the document's own: name and value each.
func (p *pptx) properties(f facts, name string) error {
	var b strings.Builder
	return p.each(name, func(tok xml.Token, _ int) error {
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "property" {
				b.Reset()
				b.WriteString(attr(t, "name") + "=")
			}
		case xml.CharData:
			return p.write(&b, t)
		case xml.EndElement:
			if t.Name.Local == "property" {
				return p.add(f, kindProperty, strings.TrimSpace(b.String()))
			}
		}
		return nil
	})
}

func (p *pptx) labels(f facts, name string) error {
	return p.each(name, func(tok xml.Token, _ int) error {
		if t, ok := tok.(xml.StartElement); ok && t.Name.Local == "label" {
			return p.add(f, kindLabel, attr(t, "id"))
		}
		return nil
	})
}

func (p *pptx) add(f facts, k kind, value string) error {
	if p.facts++; p.facts > maxFacts {
		return errTooMuch
	}
	f[fact{k, value}]++
	return nil
}

func (p *pptx) addPart(f facts, k kind, part string) error {
	h, err := p.hash(part)
	if err != nil {
		return err
	}
	return p.add(f, k, h)
}

// slide reads a slide with its notes and comments, which the slide's text does not name.
func (p *pptx) slide(f facts, name string, layouts map[string]string) error {
	if err := p.part(f, name, false, nil); err != nil {
		return err
	}
	rels, err := p.relations(name)
	if err != nil {
		return err
	}
	comments := map[string]map[string]int{}
	for _, r := range sorted(rels) {
		if r.External {
			continue
		}
		switch r.Kind {
		case "slideLayout":
			p.layout = r.Target
			err = p.add(f, kindLayout, layouts[strings.ToLower(r.Target)])
		case "notesSlide":
			err = p.part(f, r.Target, true, nil)
		case "comments":
			err = p.comments(comments, r.Target)
		}
		if err != nil {
			return err
		}
	}
	// The same comments may be kept twice, in the old form and the new: they count once, two that say the same
	// count twice.
	most := map[string]int{}
	for _, form := range comments {
		for text, n := range form {
			most[text] = max(most[text], n)
		}
	}
	for text, n := range most {
		for range n {
			if err := p.add(f, kindComment, text); err != nil {
				return err
			}
		}
	}
	return nil
}

// comments collects the texts of the old (p:cm/p:text) and the new (p188:cm … a:t) comments, by their form.
func (p *pptx) comments(into map[string]map[string]int, name string) error {
	var b strings.Builder
	in, form := false, ""
	said := func() {
		if s := tidy(b.String()); s != "" {
			if into[form] == nil {
				into[form] = map[string]int{}
			}
			into[form][s]++
		}
		b.Reset()
	}
	return p.each(name, func(tok xml.Token, _ int) error {
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "text", "t":
				in = true
			case "cm":
				form = t.Name.Space
			}
		case xml.CharData:
			if in {
				return p.write(&b, t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "text", "t":
				in = false
			case "cm", "reply":
				// A reply closes inside its comment and is counted on its own.
				said()
			case "txBody":
				// The comment's own text and its replies, whichever comes first in the part.
				said()
			}
		}
		return nil
	})
}

func (p *pptx) write(b *strings.Builder, t []byte) error {
	if p.text += len(t); p.text > maxTextBytes {
		return errTooMuch
	}
	b.Write(t)
	return nil
}

// tidy drops what a writer may change in a text without changing what it says.
func tidy(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// Extensions that hold no content: ids and guides programs write for themselves.
var quietExtensions = map[string]bool{"creationId": true, "modId": true, "colId": true, "rowId": true, "useLocalDpi": true, "sldGuideLst": true, "designElem": true, "hiddenFill": true, "hiddenLine": true, "hlinkClr": true}

// Extensions read by the elements inside them.
var readExtensions = map[string]bool{"svgBlip": true, "media": true, "sectionLst": true}

// What every notes page has: the notes, the slide's image and what the notes master fills in.
var notesPlaceholders = map[string]bool{"body": true, "sldImg": true, "hdr": true, "ftr": true, "dt": true, "sldNum": true}

// part reads a slide, a layout, a master or a notes page. Of a notes page the notes with their links count, and
// objects added to it; name, when
// given, takes the part's own name.
func (p *pptx) part(f facts, name string, notes bool, names map[string]string) error {
	rels, err := p.relations(name)
	if err != nil {
		return err
	}
	for _, r := range sorted(rels) {
		if !knownRelations[r.Kind] {
			if err := p.add(f, kindOther, r.Kind); err != nil {
				return err
			}
		}
	}
	type grid struct {
		rows, cells, merged int
		texts               table
	}
	type effect struct {
		preset, target string
		depth          int
	}
	var (
		text, equation            strings.Builder
		inBody, inRun, inEquation bool
		placeholder               string
		skip, math, ext           int // depth of the element that began it, 0 for none
		tables                    []grid
		objects                   int
		effects                   []effect // open ones; one may stand in another
	)
	k := kindText
	if notes {
		k = kindNotes
	}
	add := func(k kind, value string) error {
		if notes {
			return nil
		}
		return p.add(f, k, value)
	}
	return p.each(name, func(tok xml.Token, depth int) error {
		if skip != 0 {
			if _, ok := tok.(xml.EndElement); ok && depth == skip {
				skip = 0
			}
			return nil
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := t.Name.Local
			if ext != 0 && depth == ext+1 {
				if !quietExtensions[local] && !readExtensions[local] {
					if err := add(kindOther, local); err != nil {
						return err
					}
				}
			}
			if err := p.references(f, t, rels, notes); err != nil {
				return err
			}
			switch local {
			case "Fallback": // the same content again, for programs that cannot show it
				skip = depth
			case "ext":
				if attr(t, "uri") != "" {
					ext = depth
				}
			case "sld":
				if v := attr(t, "show"); v == "0" || v == "false" {
					return add(kindHidden, "")
				}
			case "cSld":
				if names != nil {
					names[strings.ToLower(name)] = attr(t, "name")
				}
			case "sp", "cxnSp", "pic", "graphicFrame", "grpSp":
				placeholder = ""
				if notes && local != "sp" && local != "grpSp" {
					return p.add(f, kindNotesExtra, local)
				}
				return add(kindObject, local)
			case "contentPart":
				if notes {
					return p.add(f, kindNotesExtra, local)
				}
				return add(kindInk, "")
			case "cNvPr":
				objects++
				if id, err := strconv.ParseInt(attr(t, "id"), 10, 64); err == nil && p.objects != nil && !notes {
					if _, taken := p.objects[id]; !taken {
						p.objects[id] = objects
					}
				}
				if d := tidy(attr(t, "descr")); d != "" {
					return add(kindAlt, d)
				}
			case "ph":
				if placeholder = attr(t, "type"); placeholder == "" {
					placeholder = "obj"
				}
			case "txBody":
				inBody = true
				text.Reset()
			case "fld":
				skip = depth // its text is made when the slide is shown
				return add(kindField, attr(t, "type"))
			case "oMath":
				if math == 0 {
					math = depth
					equation.Reset()
				}
			case "t":
				inRun, inEquation = math == 0, math != 0
			case "br":
				if inBody {
					text.WriteByte('\n')
				}
			case "tbl":
				tables = append(tables, grid{})
			case "tr", "tc":
				if n := len(tables); n != 0 {
					if local == "tr" {
						tables[n-1].rows++
						tables[n-1].texts = append(tables[n-1].texts, nil)
						break
					}
					tables[n-1].cells++
					if t := tables[n-1].texts; len(t) != 0 {
						t[len(t)-1] = append(t[len(t)-1], "")
					}
					if attr(t, "gridSpan") != "" || attr(t, "rowSpan") != "" {
						tables[n-1].merged++
					}
				}
			case "transition":
				return add(kindTransition, "")
			case "cTn":
				if c := attr(t, "presetClass"); c != "" {
					effects = append(effects, effect{preset: c + "/" + attr(t, "presetID"), depth: depth})
				}
			case "spTgt":
				if n := len(effects); n != 0 && effects[n-1].target == "" {
					id, _ := strconv.ParseInt(attr(t, "spid"), 10, 64)
					effects[n-1].target = strconv.Itoa(p.objects[id])
				}
			}
		case xml.CharData:
			if inEquation {
				return p.write(&equation, t)
			}
			if inRun && inBody {
				return p.write(&text, t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "sp":
				if notes && !notesPlaceholders[placeholder] {
					if err := p.add(f, kindNotesExtra, "sp"); err != nil {
						return err
					}
				}
			case "t":
				inRun, inEquation = false, false
			case "p":
				if inBody {
					text.WriteByte('\n')
				}
			case "txBody":
				inBody = false
				if n := len(tables); n != 0 && !notes {
					if t := tables[n-1].texts; len(t) != 0 && len(t[len(t)-1]) != 0 {
						t[len(t)-1][len(t[len(t)-1])-1] = tidy(text.String())
					}
				}
				if s := tidy(text.String()); s != "" && (!notes || placeholder == "body") {
					return p.add(f, k, s)
				}
			case "tbl":
				if n := len(tables); n != 0 {
					b := tables[n-1]
					tables = tables[:n-1]
					if !notes {
						p.tables = append(p.tables, b.texts)
					}
					return add(kindTable, strconv.Itoa(b.rows)+"/"+strconv.Itoa(b.cells)+"/"+strconv.Itoa(b.merged))
				}
			}
			if n := len(effects); n != 0 && depth == effects[n-1].depth {
				e := effects[n-1]
				effects = effects[:n-1]
				return add(kindAnimation, e.preset+"@"+e.target)
			}
			if depth == ext {
				ext = 0
			}
			if depth == math {
				math = 0
				return add(kindEquation, strings.TrimSpace(equation.String()))
			}
		}
		return nil
	})
}

// relationID is the r:id of an element.
func relationID(el xml.StartElement) string {
	for _, a := range el.Attr {
		if a.Name.Local == "id" && strings.HasSuffix(a.Name.Space, "/relationships") {
			return a.Value
		}
	}
	return ""
}

// references adds what the element's r: attributes point at.
func (p *pptx) references(f facts, el xml.StartElement, rels map[string]relation, notes bool) error {
	if notes {
		if id := relationID(el); id != "" && el.Name.Local == "hlinkClick" {
			if r, ok := rels[id]; ok {
				value := "slide"
				if r.External {
					value = r.Target
				}
				return p.add(f, kindNotesLink, value)
			}
		}
		return nil
	}
	if action := attr(el, "action"); action != "" && relationID(el) == "" && (el.Name.Local == "hlinkClick" || el.Name.Local == "hlinkHover" || el.Name.Local == "hlinkMouseOver") {
		if err := p.add(f, kindLink, action); err != nil {
			return err
		}
	}
	for _, a := range el.Attr {
		if !strings.HasSuffix(a.Name.Space, "/relationships") || a.Value == "" {
			continue
		}
		r, ok := rels[a.Value]
		if !ok {
			continue // the reference was broken before
		}
		if err := p.reference(f, el.Name.Local, r); err != nil {
			return err
		}
	}
	return nil
}

func (p *pptx) reference(f facts, element string, r relation) error {
	switch r.Kind {
	case "slideLayout", "slideMaster", "theme":
		return nil // the lists of a master
	case "hyperlink", "slide":
		if r.External {
			return p.add(f, kindLink, r.Target)
		}
		if p.links != nil {
			p.links[strings.ToLower(r.Target)]++
		}
		return p.add(f, kindLink, "slide")
	case "image":
		if element == "svgBlip" { // beside the picture every program shows
			return p.add(f, kindVector, "")
		}
		if r.External {
			return p.add(f, kindPicture, r.Target)
		}
		return p.addPart(f, kindPicture, r.Target)
	case "media", "video", "audio":
		if element == "videoFile" || element == "audioFile" {
			if !r.External {
				return nil // the same file as p14:media, which is counted
			}
			return p.add(f, kindMedia, r.Target)
		}
		return p.addPart(f, kindMedia, r.Target)
	case "chart", "chartEx":
		return p.chart(f, r)
	case "diagramData":
		value, err := p.points(r.Target)
		if err != nil {
			return err
		}
		return p.add(f, kindDiagram, value)
	case "diagramLayout", "diagramQuickStyle", "diagramColors", "diagramDrawing", "tags":
		return nil
	case "oleObject", "package", "control":
		if r.External {
			return p.add(f, kindEmbedded, r.Target)
		}
		return p.addPart(f, kindEmbedded, r.Target)
	}
	return nil // knownRelations has the rest
}

// chart counts a chart by the names and numbers it shows, and the workbook they come from.
func (p *pptx) chart(f facts, r relation) error {
	if r.External {
		return p.add(f, kindChart, r.Target)
	}
	value, err := p.words(r.Target)
	if err != nil {
		return err
	}
	if err := p.add(f, kindChart, value); err != nil {
		return err
	}
	rels, err := p.relations(r.Target)
	if err != nil {
		return err
	}
	for _, r := range sorted(rels) {
		if r.Kind == "package" && !r.External {
			if err := p.addPart(f, kindWorkbook, r.Target); err != nil {
				return err
			}
		}
	}
	return nil
}

// words are the texts and values of a chart, in the part's order.
func (p *pptx) words(name string) (string, error) {
	var b strings.Builder
	in := false
	err := p.each(name, func(tok xml.Token, _ int) error {
		switch t := tok.(type) {
		case xml.StartElement:
			in = t.Name.Local == "t" || t.Name.Local == "v"
		case xml.CharData:
			if in {
				return p.write(&b, t)
			}
		case xml.EndElement:
			if in {
				in = false
				b.WriteByte('\n')
			}
		}
		return nil
	})
	return b.String(), err
}

// points are the texts of a diagram's points. A writer may join the runs of a point and store the points in
// another order.
func (p *pptx) points(name string) (string, error) {
	var (
		b    strings.Builder
		in   bool
		said []string
	)
	err := p.each(name, func(tok xml.Token, _ int) error {
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "pt":
				b.Reset()
			case "t":
				in = true
			}
		case xml.CharData:
			if in {
				return p.write(&b, t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				in = false
			case "p", "br":
				b.WriteByte(' ')
			case "pt":
				if words := strings.Join(strings.Fields(b.String()), " "); words != "" {
					said = append(said, words)
				}
			}
		}
		return nil
	})
	slices.Sort(said)
	return strings.Join(said, "\n"), err
}
