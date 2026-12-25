package wordcraft

import (
	"encoding/json"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// pageParams is what insert_blocks puts on every page: a line in the header, a line in the footer and the
// page's number below it. Only a side of the page that is still empty is written.
type pageParams struct {
	Header string `json:"page_header"`
	Footer string `json:"page_footer"`
	Number string `json:"page_number"` // the alignment
}

const pageSchema = `"page_header":{"type":"string","minLength":1,"description":"a line at the top of every page; only in a document without a header"},` +
	`"page_footer":{"type":"string","minLength":1,"description":"a line at the bottom of every page; only in a document without a footer"},` +
	`"page_number":{"enum":["left","center","right"],"description":"the number of the page at the bottom of every page; only in a document without a footer"}`

func (p pageParams) set() bool    { return p != pageParams{} }
func (p pageParams) footer() bool { return p.Footer != "" || p.Number != "" }

// section is the part of a section's properties that names its headers and footers.
type section struct {
	Headers map[string]*int `json:"headers"`
	Footers map[string]*int `json:"footers"`
}

func used(side map[string]*int) bool {
	for _, id := range side {
		if id != nil {
			return true
		}
	}
	return false
}

func (p pageParams) check(m *model) error {
	if !p.set() {
		return nil
	}
	for _, line := range []string{p.Header, p.Footer} {
		if line != "" && !textOK(line, false) {
			return invalid("page_header and page_footer are a single line of text each")
		}
	}
	switch p.Number {
	case "", "left", "center", "right":
	default:
		return invalid("page_number is left, center or right")
	}
	var last section
	var body []struct {
		Section json.RawMessage `json:"section"`
	}
	if json.Unmarshal(m.top["lastSection"], &last) != nil || json.Unmarshal(m.top["body"], &body) != nil {
		return craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	for _, b := range body {
		if len(b.Section) != 0 && string(b.Section) != "null" {
			return invalid("this document has several sections with their own headers and footers; the person sets them in the editor")
		}
	}
	if p.Header != "" && used(last.Headers) {
		return invalid("this document has a header already; change its text with replace_text")
	}
	if p.footer() && used(last.Footers) {
		return invalid("this document has a footer already; change its text with replace_text")
	}
	return nil
}

func (p pageParams) commands(add func(string, map[string]any)) {
	if p.Header != "" {
		add("insert.header", map[string]any{"text": p.Header})
	}
	if p.Footer != "" {
		add("insert.footer", map[string]any{"text": p.Footer})
	}
	if p.Number != "" {
		add("insert.pageNumber", map[string]any{"position": "bottom", "align": p.Number})
	}
}

// verify compares the headers, footers and section of the result with the request: exactly the parts asked for
// are new, each holds what was asked, and nothing else about the page changed.
func (p pageParams) verify(a, b *model) error {
	var old, now map[string]json.RawMessage
	if len(a.top["lastSection"]) != 0 && json.Unmarshal(a.top["lastSection"], &old) != nil ||
		len(b.top["lastSection"]) != 0 && json.Unmarshal(b.top["lastSection"], &now) != nil {
		return lostFidelity("page settings unreadable")
	}
	var parts, had map[string]json.RawMessage
	if len(b.top["parts"]) != 0 && json.Unmarshal(b.top["parts"], &parts) != nil || len(a.top["parts"]) != 0 && json.Unmarshal(a.top["parts"], &had) != nil {
		return lostFidelity("headers and footers unreadable")
	}
	for _, side := range []pageSide{{"headers", "header", p.Header != "", p.Header, ""}, {"footers", "footer", p.footer(), p.Footer, p.Number}} {
		if !side.asked {
			continue
		}
		var refs map[string]*json.Number
		if json.Unmarshal(now[side.field], &refs) != nil || refs["default"] == nil {
			return lostFidelity("the document has no " + side.kind)
		}
		id := refs["default"].String()
		delete(refs, "default")
		for _, other := range refs {
			if other != nil {
				return lostFidelity("the document has another " + side.kind)
			}
		}
		if _, existed := had[id]; existed || !side.holds(parts[id]) {
			return lostFidelity("the " + side.kind + " differs")
		}
		delete(parts, id)
		delete(old, side.field)
		delete(now, side.field)
	}
	for key := range union(old, now) {
		if !equalJSON(old[key], now[key]) {
			return lostFidelity("the engine changed the page settings")
		}
	}
	for key := range union(had, parts) {
		if !equalJSON(had[key], parts[key]) {
			return lostFidelity("the engine changed a header, footer or note")
		}
	}
	return nil
}

// pageSide is the header or the footer that was asked for.
type pageSide struct {
	field, kind  string
	asked        bool
	text, number string
}

// holds: the part is the line of text, then the page's number, and nothing else.
func (s pageSide) holds(part json.RawMessage) bool {
	var got struct {
		Kind   string `json:"kind"`
		Blocks []struct {
			block
			Props struct {
				Align string `json:"align"`
			} `json:"props"`
		} `json:"blocks"`
	}
	if json.Unmarshal(part, &got) != nil || got.Kind != s.kind {
		return false
	}
	blocks := got.Blocks
	if s.text != "" {
		if len(blocks) == 0 || blocks[0].Kind != "para" || blocks[0].Text != s.text || len(blocks[0].Objects) != 0 {
			return false
		}
		blocks = blocks[1:]
	}
	if s.number != "" {
		var field struct {
			Type  string `json:"type"`
			Instr string `json:"instr"`
		}
		if len(blocks) == 0 || blocks[0].Kind != "para" || blocks[0].Text != "\ufffc" || len(blocks[0].Objects) != 1 || blocks[0].Props.Align != s.number ||
			json.Unmarshal(blocks[0].Objects[0], &field) != nil || field.Type != "field" || field.Instr != "PAGE" {
			return false
		}
		blocks = blocks[1:]
	}
	return len(blocks) == 0
}
