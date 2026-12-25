package sheetproof

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// A workbook Crewship starts with has no theme. The first full save gives it
// one, and with it other words for what was there: the automatic text colour
// becomes the theme's text colour, Calibri the theme's font. dropUsual takes
// exactly these additions out again, so that the rest is compared as it is.

const relCore = "http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties"

func (p *pkg) bare() bool {
	for _, x := range p.parts {
		if strings.HasSuffix(x.kind, "theme+xml") || strings.HasSuffix(x.kind, "properties+xml") {
			return false
		}
	}
	main, err := p.one(p.root, "officeDocument")
	if err != nil || main == nil {
		return false
	}
	styles, err := p.one(main.rels, "styles")
	if err != nil || styles == nil || styles.doc == nil {
		return false
	}
	// Only fonts that say Calibri and no colour mean the same with the theme.
	for name, want := range map[string]string{"fonts": blankFonts, "cellStyleXfs": blankStyles} {
		n := styles.doc.child(name)
		if n == nil {
			return false
		}
		if got, err := plain(n); err != nil || digest(got) != want {
			return false
		}
	}
	return true
}

// The fonts and cell styles of the workbook Crewship starts with, and the
// theme the Sheet engine gives it: SHA-256 of their plain form.
const (
	blankFonts  = "99fcc0284357310c7a8e7e42abd73638d3656a8b08e173dfc587b47fcaf76777"
	blankStyles = "bbdf6aa7f4e1a0bd83dec7045af777bde96423f40a53da029f7e6e0b9042f403"
	blankTheme  = "de074ce53e2e8022b10f3f0d3d581afc593291837923ef7ab5380383e0da1cd9"
)

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// moved says that the list of sheets changes, and with it which one is open.
func (p *pkg) dropUsual(before *pkg, moved bool) error {
	main, err := p.one(p.root, "officeDocument")
	if err != nil || main == nil || main.doc == nil {
		return errors.New("no workbook")
	}
	was, err := before.one(before.root, "officeDocument")
	if err != nil || was == nil || was.doc == nil {
		return errors.New("no workbook")
	}
	drop := func(rels []relationship, usual func(relationship, *part) bool) ([]relationship, error) {
		var out []relationship
		for _, r := range rels {
			x := p.parts[r.target]
			if r.external || !strings.HasSuffix(r.kind, "/theme") && !strings.HasSuffix(r.kind, "-properties") {
				out = append(out, r)
				continue
			}
			if x == nil || len(x.rels) > 0 || !usual(r, x) {
				return nil, errors.New("a new " + r.kind[strings.LastIndexByte(r.kind, '/')+1:])
			}
			delete(p.parts, x.name)
		}
		return out, nil
	}
	if p.root, err = drop(p.root, func(r relationship, x *part) bool {
		if x.doc == nil {
			return false
		}
		if r.kind == relCore {
			return x.doc.name == "coreProperties" && len(x.doc.kids) == 0 && len(x.doc.attrs) == 0 && x.doc.text == ""
		}
		kids := x.doc.kids
		return r.kind == relDoc+"extended-properties" && len(x.doc.attrs) == 0 && len(kids) == 1 && kids[0].name == "Application"
	}); err != nil {
		return err
	}
	themed := false
	if main.rels, err = drop(main.rels, func(r relationship, x *part) bool {
		themed = r.kind == relDoc+"theme" && usualTheme(x.doc)
		return themed
	}); err != nil {
		return err
	}
	main.doc = withoutNew(main.doc, was.doc, moved, map[string]string{"workbookPr": "", "calcPr": ` :calcId="191029"`, "bookViews": "", "fileVersion": ` :appName="gridcraft"`})
	styles, err := p.one(main.rels, "styles")
	if err != nil || styles == nil || styles.doc == nil {
		return errors.New("no styles")
	}
	old, err := before.one(was.rels, "styles")
	if err != nil || old == nil || old.doc == nil {
		return errors.New("no styles")
	}
	styles.doc = withoutNew(styles.doc, old.doc, moved, map[string]string{"dxfs": ` :count="0"`, "tableStyles": ` :count="0" :defaultPivotStyle="PivotStyleLight16" :defaultTableStyle="TableStyleMedium2"`})
	for _, font := range styles.doc.child("fonts").list() {
		calibri := font.child("name").get("val") == "Calibri"
		var kids []*node
		for _, k := range font.kids {
			if themed && (k.is("color") && attrsOf(k) == ` :theme="1"` || k.is("scheme") && attrsOf(k) == ` :val="minor"` && calibri) {
				continue
			}
			kids = append(kids, k)
		}
		font.kids = kids
	}
	// The second fill of every workbook is this pattern; its background is
	// automatic with and without saying so.
	for _, fill := range styles.doc.child("fills").list() {
		if k := fill.child("patternFill"); k != nil && attrsOf(k) == ` :patternType="gray125"` && len(k.kids) == 1 && k.kids[0].is("bgColor") && attrsOf(k.kids[0]) == ` :indexed="64"` {
			k.kids = nil
		}
	}
	return nil
}

// withoutNew leaves out the elements that before did not have and that say
// nothing: with these attributes and no content.
func withoutNew(now, before *node, moved bool, usual map[string]string) *node {
	out := *now
	out.kids = nil
	for _, k := range now.kids {
		attrs, known := usual[k.name]
		if known && k.space == nsMain && before.child(k.name) == nil && k.text == "" {
			if k.name == "bookViews" {
				if len(k.kids) == 1 && len(k.kids[0].kids) == 0 && (attrsOf(k.kids[0]) == ` :activeTab="0"` || moved && attrsWithout(k.kids[0], "activeTab") == "" || attrsOf(k.kids[0]) == "") {
					continue
				}
			} else if got := strings.TrimSuffix(attrsOf(k), ` :fullCalcOnLoad="1"`); len(k.kids) == 0 && got == attrs {
				if got == attrsOf(k) {
					continue
				}
				copied := *k // the request for a calculation is looked at later
				copied.attrs = []attr{{name: "fullCalcOnLoad", value: "1"}}
				k = &copied
			}
		}
		out.kids = append(out.kids, k)
	}
	return &out
}

// usualTheme: exactly the theme the Sheet engine writes, every colour and font.
func usualTheme(doc *node) bool {
	if doc == nil || doc.space != nsDrawing || doc.name != "theme" {
		return false
	}
	got, err := plain(doc)
	return err == nil && digest(got) == blankTheme
}

// themeFont is the font a workbook's theme names as minor or major, or "".
func (b *book) themeFont(scheme string) string {
	if b.pkg == nil || b.main == nil || scheme != "minor" && scheme != "major" {
		return ""
	}
	theme, err := b.one(b.main.rels, "theme")
	if err != nil || theme == nil || theme.doc == nil {
		return ""
	}
	var fonts, latin []*node
	if theme.doc.find(nsDrawing, scheme+"Font", &fonts); len(fonts) != 1 {
		return ""
	}
	if fonts[0].find(nsDrawing, "latin", &latin); len(latin) != 1 {
		return ""
	}
	return latin[0].get("typeface")
}
