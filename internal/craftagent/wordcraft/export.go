package wordcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

const exportName = "document.pdf"

var _ craftagent.PDFExporter = (*Adapter)(nil)

// ExportPDF draws a saved document with the engine's own PDF export: the final
// text, as Word's No Markup shows it. strict makes the engine refuse a
// character no font here can draw, instead of leaving a box in its place.
func (a *Adapter) ExportPDF(ctx context.Context, doc craftagent.Document, saved []byte) (craftagent.PDFExport, error) {
	none := craftagent.PDFExport{}
	if len(saved) > MaxDocumentBytes {
		return none, craftagent.Refuse(craftagent.ReasonTooLarge, map[string]int{"max_bytes": MaxDocumentBytes})
	}
	shown, err := shownText(saved)
	if err != nil {
		return none, err
	}
	e, err := a.engine(ctx, doc)
	if err != nil {
		return none, err
	}
	out, err := a.exec(ctx, e, saved, exportName, func(input, output string) []string {
		params, _ := json.Marshal(map[string]any{"path": output, "strict": true, "markup": false})
		return []string{"run", "--file", input, "--cmd", "file.exportPdf=" + string(params)}
	})
	if err != nil {
		return none, err
	}
	if out.failed {
		if missing := notDrawn(out.stderr); missing != nil {
			return none, &craftagent.Refusal{Reason: craftagent.ReasonNotSavable, Message: "The Word document can't be drawn as a PDF; nothing was created.",
				Hint: "detail names what can't be drawn. Change it in the Word document, or tell the person.", Retry: craftagent.RetryFix, Detail: missing}
		}
		return none, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if !bytes.HasPrefix(out.file, []byte("%PDF-")) {
		return none, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	shown.PDF = out.file
	return shown, nil
}

var (
	missingCharacters = regexp.MustCompile(`strict: (?:\d+ characters? cannot be drawn[^:;]*: )((?:U\+[0-9A-F]{4,6} \(×\d+\)(?:, )?)+)`)
	missingCodePoint  = regexp.MustCompile(`U\+[0-9A-F]{4,6}`)
	missingPictures   = regexp.MustCompile(`(?:strict: |; )\d+ picture\(s\) left out`)
)

// notDrawn is what the engine's strict export says it can't draw, or nil. Only
// these two reports are known, and of them only the code points and that a
// picture is missing: the rest of what the engine prints can hold the
// document's text or names, and a refusal is kept.
func notDrawn(stderr string) map[string]any {
	out := map[string]any{}
	if m := missingCharacters.FindStringSubmatch(stderr); m != nil {
		points := missingCodePoint.FindAllString(m[1], -1)
		out["characters"] = points[:min(len(points), 20)]
	}
	if missingPictures.MatchString(stderr) {
		out["pictures"] = "a picture is missing or can't be read"
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// shownPara is what of a paragraph decides which text a page shows.
type shownPara struct {
	block
	Section json.RawMessage `json:"section"`
}

func jsonSet(raw json.RawMessage) bool { return len(raw) != 0 && string(raw) != "null" }

// text is the paragraph without what a tracked change deleted and without
// hidden text.
func (b *shownPara) text() string {
	lens := b.runLens()
	if lens == nil {
		return b.Text
	}
	var out strings.Builder
	off := 0
	for k, n := range lens {
		var run struct {
			Props struct {
				Del      json.RawMessage `json:"del"`
				MoveFrom json.RawMessage `json:"moveFrom"`
				Hidden   json.RawMessage `json:"hidden"`
			} `json:"props"`
		}
		_ = json.Unmarshal(b.Runs[k], &run)
		if !jsonSet(run.Props.Del) && !jsonSet(run.Props.MoveFrom) && string(run.Props.Hidden) != "true" {
			out.WriteString(b.Text[off : off+n])
		}
		off += n
	}
	return out.String()
}

// shownText reads from a saved document the text its pages show, as pieces to
// look for in the PDF: the body, and the page header and footer when the
// document has just one of each. Rest says that it holds more text than that.
func shownText(saved []byte) (craftagent.PDFExport, error) {
	out := craftagent.PDFExport{}
	refused := craftagent.Refuse(craftagent.ReasonEngine, nil)
	if !json.Valid(saved) {
		return out, refused
	}
	var body, parts, last, settings []byte
	eachMember(saved, func(key string, value []byte) bool {
		switch key {
		case "body":
			body = value
		case "parts":
			parts = value
		case "lastSection":
			last = value
		case "settings":
			settings = value
		case "comments":
			out.Comments = jsonCount(value)
		case "revisions":
			out.Changes = jsonCount(value)
		}
		return true
	})

	sections, failed := 1, false
	var each func(value []byte, depth int, piece func(string))
	each = func(value []byte, depth int, piece func(string)) {
		if depth > maxScanDepth {
			failed = true
			return
		}
		if value[0] == '[' {
			eachElement(value, func(v []byte) { each(v, depth+1, piece) })
			return
		}
		if value[0] != '{' {
			return
		}
		para := false
		eachMember(value, func(key string, v []byte) bool {
			para = key == "kind" && string(v) == `"para"`
			return key != "kind"
		})
		if !para {
			eachMember(value, func(_ string, v []byte) bool { each(v, depth+1, piece); return true })
			return
		}
		var b shownPara
		if json.Unmarshal(value, &b) != nil {
			failed = true
			return
		}
		if jsonSet(b.Section) {
			sections++
		}
		// An object (a field, a picture), a tab and a break stand between pieces.
		for _, s := range strings.FieldsFunc(b.text(), func(r rune) bool { return r == '\ufffc' || unicode.IsControl(r) }) {
			if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
				piece(s)
			}
		}
	}
	take := func(s string) { out.Text = append(out.Text, s) }
	if len(body) != 0 {
		each(body, 0, take)
	}

	var page struct {
		Headers, Footers struct {
			Default *json.Number `json:"default"`
		}
		TitlePage bool `json:"titlePage"`
	}
	var set struct {
		EvenOdd bool `json:"evenOddHeaders"`
	}
	if len(last) != 0 && json.Unmarshal(last, &page) != nil || len(settings) != 0 && json.Unmarshal(settings, &set) != nil {
		return out, refused
	}
	used := map[string]bool{}
	if sections == 1 && !page.TitlePage && !set.EvenOdd {
		for _, id := range []*json.Number{page.Headers.Default, page.Footers.Default} {
			if id != nil {
				used[id.String()] = true
			}
		}
	}
	eachMember(parts, func(id string, part []byte) bool {
		var kind string
		var blocks []byte
		eachMember(part, func(key string, v []byte) bool {
			switch key {
			case "kind":
				_ = json.Unmarshal(v, &kind)
			case "blocks":
				blocks = v
			}
			return true
		})
		switch {
		case len(blocks) == 0 || kind == "comment":
		case used[id]:
			each(blocks, 0, take)
			out.Pages = true
		default:
			each(blocks, 0, func(string) { out.Rest = true })
		}
		return true
	})
	if failed {
		return out, refused
	}
	return out, nil
}
