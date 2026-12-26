package wordcraft

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

const (
	// maxText bounds one text value (the engine's own text.insert cap is per
	// line; one paragraph never needs more).
	maxText = 64 << 10
	// maxFind bounds a search string.
	maxFind = 1000
	// maxStyle bounds a style name.
	maxStyle = 128
	// maxTableRows / Cols bound an inserted table.
	maxTableRows = 200
	maxTableCols = 20
	// maxReadBlocks / maxReadText bound one read_document answer.
	maxReadBlocks = 200
	maxReadText   = 4000
)

func utfValid(s string) bool { return utf8.ValidString(s) }

// toolSpec is one agent tool: the registry commands it runs (all must be in
// the pinned engine), its input schema and how it turns params into those
// commands on the base document.
type toolSpec struct {
	engine      []string
	description string
	schema      string
	plan        func(m *model, params json.RawMessage) (plan, error)
}

// commands are the registry commands the tool needs: its own, and the one that
// turns AutoCorrect off before any write.
func (s toolSpec) commands() []string {
	if s.plan == nil {
		return s.engine
	}
	return append([]string{"tools.autocorrect"}, s.engine...)
}

type plan struct {
	commands []command
	changes  []craftagent.Change
	warnings []string
	// styles the commands name: when the engine fails, one the document does
	// not have is the likely reason, and the agent can fix that.
	styles []string
	// stored is Candidate.Stored: only what verify.go proves of the result.
	stored json.RawMessage
	// pictures are the sources of the pictures the commands put in, and at the
	// index of each one's paragraph.
	pictures []string
	at       []int
}

const paragraphNote = " Use read_document's index for paragraph or after. Match an ordinal such as 'second paragraph' to paragraph_number (headings count), unless the user specifies body text only. If unclear, confirm the opening words before editing."

var tools = map[string]toolSpec{
	"read_document": {
		engine:      []string{"document.inspect"},
		description: "Read body blocks and formatting runs. paragraph_number counts paragraphs from 1, including headings and excluding tables. Pass the corresponding zero-based block index to write tools. A table comes with the texts of its cells in `rows`; row 1 is the first, the header included (edit_table).",
		schema:      `{"type":"object","properties":{"start":{"type":"integer","minimum":0},"limit":{"type":"integer","minimum":1,"maximum":200}},"additionalProperties":false}`,
	},
	"replace_text": {
		engine:      []string{"edit.replaceAll"},
		description: "Replace every occurrence of a literal text, in the body, headers, footers, notes and text boxes. Formatting of the surrounding text stays. To fill in a template or change several texts send them all in one call as `replacements` instead of find and replace. Each is found in the document as it is before the call; texts that overlap, or that another replacement would create, are refused and go in separate calls. An empty replace deletes the text. Name each text once, a template's field whole with its brackets; a replacement is a single line. The answer warns about each text that was not found.",
		schema:      `{"type":"object","properties":{"find":{"type":"string","minLength":1,"maxLength":1000},"replace":{"type":"string","description":"with find; empty deletes the text"},"replacements":{"type":"array","minItems":1,"maxItems":100,"items":{"type":"object","required":["find","replace"],"properties":{"find":{"type":"string","minLength":1,"maxLength":1000},"replace":{"type":"string"}},"additionalProperties":false}},"match_case":{"type":"boolean"},"whole_word":{"type":"boolean"}},"additionalProperties":false}`,
		plan:        planReplace,
	},
	"rewrite_paragraph": {
		engine:      []string{"select.range", "text.insert"},
		description: "Rewrite one paragraph. Check the target with `expect` set to the current text. Use `text` for uniform formatting. When read_document shows `runs`, you must supply `runs`: one new text per run, in order, exactly as read_document lists the paragraph's `runs`; each run keeps its own formatting. Refused on a paragraph holding pictures, fields, comments, notes or tracked changes." + paragraphNote,
		schema:      `{"type":"object","required":["paragraph"],"properties":{"paragraph":{"type":"integer","minimum":0},"text":{"type":"string","minLength":1},"runs":{"type":"array","minItems":1,"items":{"type":"string","minLength":1}},"expect":{"type":"string","description":"the paragraph's current text as read; refused if it differs"}},"additionalProperties":false}`,
		plan:        planRewrite,
	},
	"insert_paragraph": {
		engine:      []string{"caret.set", "text.newParagraph", "text.insert", "para.style"},
		description: "Insert a new paragraph after a paragraph, optionally with a paragraph style (name or id, e.g. \"Heading 2\"). After a list item the new paragraph continues the list." + paragraphNote,
		schema:      `{"type":"object","required":["after","text"],"properties":{"after":{"type":"integer","minimum":0},"text":{"type":"string","minLength":1},"style":{"type":"string"}},"additionalProperties":false}`,
		plan:        planInsert,
	},
	"set_paragraph_style": {
		engine:      []string{"caret.set", "para.style"},
		description: "Apply a paragraph style (name or id, e.g. \"Heading 1\", \"Title\", \"Normal\") to one paragraph." + paragraphNote,
		schema:      `{"type":"object","required":["paragraph","style"],"properties":{"paragraph":{"type":"integer","minimum":0},"style":{"type":"string","minLength":1}},"additionalProperties":false}`,
		plan:        planStyle,
	},
	"format_text": {
		engine:      []string{"select.range", "format.set"},
		description: "Set character formatting (bold, italic, underline, strike, highlight) on a text inside one paragraph, or on the whole paragraph when `text` is left out. Each value is set as given, never toggled." + paragraphNote,
		schema:      `{"type":"object","required":["paragraph"],"properties":{"paragraph":{"type":"integer","minimum":0},"text":{"type":"string","minLength":1},"occurrence":{"type":"integer","minimum":1},"bold":{"type":"boolean"},"italic":{"type":"boolean"},"underline":{"type":"boolean"},"strike":{"type":"boolean"},"highlight":{"enum":["none","yellow","brightGreen","turquoise","pink","blue","red","green","gray25"]}},"additionalProperties":false}`,
		plan:        planFormat,
	},
	"set_list": {
		engine:      []string{"caret.set", "para.bullets", "para.numbering"},
		description: "Make one paragraph a bulleted or numbered list item, or take it out of a list (none)." + paragraphNote,
		schema:      `{"type":"object","required":["paragraph","kind"],"properties":{"paragraph":{"type":"integer","minimum":0},"kind":{"enum":["bullet","numbered","none"]}},"additionalProperties":false}`,
		plan:        planList,
	},
	"start_on_new_page": {
		engine:      []string{"caret.set", "para.pageBreakBefore"},
		description: "Make one paragraph start on a new page (Word's \"Page break before\"), for example a heading. Its text and formatting stay and no blank paragraph is added. Send `enabled` false to stop it. A paragraph inside a table cannot be named." + paragraphNote,
		schema:      `{"type":"object","required":["paragraph"],"properties":{"paragraph":{"type":"integer","minimum":0},"enabled":{"type":"boolean","description":"true when left out"}},"additionalProperties":false}`,
		plan:        planNewPage,
	},
	"insert_blocks": {
		engine: []string{"caret.set", "text.newParagraph", "para.reset", "format.clear", "para.style", "para.bullets", "para.numbering",
			"para.align", "para.spacing", "para.pageBreakBefore", "para.keepNext", "text.insert", "select.range", "format.set", "insert.spreadsheet", "table.selectColumn", "insert.picture",
			"insert.header", "insert.footer", "insert.pageNumber"},
		description: "Write several blocks in one call and one version: paragraphs with a style, lists, tables and pictures, in order, after a paragraph, and the page's header, footer and number. Use it to draft a document or a section instead of one call per paragraph. Text is saved exactly as sent." + paragraphNote,
		schema:      blocksSchema,
		plan:        planBlocks,
	},
	"edit_table": {
		engine: []string{"caret.set", "select.range", "text.insert", "text.delete", "table.insertRowAbove", "table.insertRowBelow", "table.deleteRow", "para.style", "para.align"},
		description: "Change a table that is already in the document: set the text of cells, add rows (lines, items) and delete rows, all in one call. `table` is the table's index in read_document. Rows and columns count from 1, the header row included, as `rows` of read_document lists them; every number means the table as you read it, before this call. A column is the place of the cell in its row's list: a cell merged across columns counts once. " +
			"Every item needs `first_cell`, the text of the first cell of its row as read, before this call; for a new row that is the row `after`, never a text of the new row. If it differs, nothing is changed and you get the current text. " +
			"A cell's text is a string on a single line, an amount too (\"1 500\"). A row is changed or deleted, not both. A cell keeps its formatting. A new row goes below row `after` and looks like it; below the header it looks like the next row. Several rows with the same `after` go in the order you send them. `after` can be a row you delete in the same call: the new row takes its place. To add an item above a total row, give the row before the total. Totals are plain text: change them in the same call.",
		schema: `{"type":"object","required":["table"],"properties":{"table":{"type":"integer","minimum":0},"cells":{"type":"array","maxItems":200,"items":{"type":"object","required":["row","first_cell","column","text"],"properties":{"row":{"type":"integer","minimum":1},"first_cell":{"type":"string","description":"current text of the first cell of this row, as read"},"column":{"type":"integer","minimum":1},"text":{"type":"string","description":"the new text of the cell"}},"additionalProperties":false}},"add_rows":{"type":"array","maxItems":200,"items":{"type":"object","required":["after","first_cell","cells"],"properties":{"after":{"type":"integer","minimum":0,"description":"the row above the new one; 0 puts it first"},"first_cell":{"type":"string","description":"current text of the first cell of row after, or of row 1 when after is 0"},"cells":{"type":"array","minItems":1,"maxItems":63,"items":{"type":"string"},"description":"the texts of the new row"}},"additionalProperties":false}},"delete_rows":{"type":"array","maxItems":200,"items":{"type":"object","required":["row","first_cell"],"properties":{"row":{"type":"integer","minimum":1},"first_cell":{"type":"string","description":"current text of the first cell of this row, as read"}},"additionalProperties":false}}},"additionalProperties":false}`,
		plan:   planTableEdit,
	},
	"delete_blocks": {
		engine:      []string{"caret.set", "select.range", "text.delete", "table.deleteTable"},
		description: "Delete (remove) whole paragraphs and tables from the body: the blocks from index `first` to `last` of read_document, both included; leave `last` out for one block. Use it to remove a paragraph, clause, section, list item, picture, table or empty line. What stays keeps its text and style. Send `expect` with the text of the first block as it is now (after an edit of yours, the new text) and, for several blocks, `expect_last` with the text of the last; of a table, the text of its first cell. If they differ, nothing is deleted and you get the current text. Pictures and bookmarks in the blocks are listed and stay until you send `with_objects` true. To delete words inside a paragraph use replace_text, for rows of a table edit_table." + paragraphNote,
		schema:      `{"type":"object","required":["first","expect"],"properties":{"first":{"type":"integer","minimum":0},"last":{"type":"integer","minimum":0},"expect":{"type":"string","description":"the first block's current text as read (a table: its first cell); empty for an empty paragraph"},"expect_last":{"type":"string","description":"the same for the last block; required when last is after first"},"with_objects":{"type":"boolean","description":"also delete the pictures and bookmarks in the blocks"}},"additionalProperties":false}`,
		plan:        planDelete,
	},
	"insert_table": {
		engine:      []string{"caret.set", "insert.spreadsheet"},
		description: "Insert a table filled with the given rows after a paragraph. `header` repeats the first row on each page." + paragraphNote,
		schema:      `{"type":"object","required":["after","rows"],"properties":{"after":{"type":"integer","minimum":0},"rows":{"type":"array","minItems":1,"maxItems":200,"items":{"type":"array","minItems":1,"maxItems":20,"items":{"type":"string"}}},"header":{"type":"boolean"}},"additionalProperties":false}`,
		plan:        planTable,
	},
}

// decodeParams decodes params strictly into v: unknown fields are refused.
func decodeParams(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.More() {
		return craftagent.Refuse(craftagent.ReasonInvalid, nil)
	}
	return nil
}

func invalid(detail string) error {
	return craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"problem": detail})
}

func target(i int) string { return "p:" + strconv.Itoa(i) }

// paragraph returns body paragraph i of the base, or a refusal naming why a
// write cannot be placed there (the engine would clamp a bad position to the
// last paragraph and write somewhere else).
func (m *model) paragraph(i int) (*block, error) {
	if i < 0 || i >= len(m.body) {
		return nil, invalid("no paragraph " + strconv.Itoa(i) + "; the body has " + strconv.Itoa(len(m.body)) + " blocks")
	}
	b := &m.body[i]
	if b.Kind != "para" {
		return nil, invalid("block " + strconv.Itoa(i) + " is a " + b.Kind + ", not a paragraph")
	}
	return b, nil
}

func pos(block, off int) map[string]int { return map[string]int{"block": block, "off": off} }

// maxReplacements bounds the pairs of one replace_text call.
const maxReplacements = 100

func planReplace(m *model, raw json.RawMessage) (plan, error) {
	// replace is a pointer: a call that leaves it out must not delete the text.
	type pair struct {
		Find    *string `json:"find"`
		Replace *string `json:"replace"`
	}
	var p struct {
		pair
		Replacements []pair `json:"replacements"`
		MatchCase    bool   `json:"match_case"`
		WholeWord    bool   `json:"whole_word"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return plan{}, err
	}
	pairs := p.Replacements
	if len(pairs) == 0 {
		pairs = []pair{p.pair}
	} else if p.pair != (pair{}) || len(pairs) > maxReplacements {
		return plan{}, invalid("send either find and replace, or replacements with at most " + strconv.Itoa(maxReplacements) + " pairs")
	}
	texts := m.texts()
	out := plan{changes: []craftagent.Change{{Kind: "text", Target: "document"}}}
	list := make([]replacement, 0, len(pairs))
	for _, r := range pairs {
		if r.Find == nil || r.Replace == nil {
			return plan{}, invalid("find and replace are both required; to delete the text send an empty replace")
		}
		find, with := *r.Find, *r.Replace
		if !textOK(find, false) || len(find) > maxFind || !textOK(with, true) {
			return plan{}, invalid("find must be 1 to 1000 characters and replace a single line of text")
		}
		if slices.ContainsFunc(list, func(o replacement) bool {
			return o.find == find || !p.MatchCase && strings.EqualFold(o.find, find)
		}) {
			return plan{}, invalid(strconv.Quote(cut(find, 80)) + " is there twice; send each text once")
		}
		f := newFinder(find, p.MatchCase, p.WholeWord)
		list = append(list, replacement{find, with, f})
		if !slices.ContainsFunc(texts, func(t string) bool { return len(f.in(t)) > 0 }) {
			out.warnings = append(out.warnings, "No text in the document matches "+strconv.Quote(cut(find, 80))+", so nothing was replaced for it. Read the document for the exact words.")
		}
		// special:false takes both texts literally: no ^p/^t codes, wildcards or
		// regular expressions, and no AutoFormat quote curling.
		out.commands = append(out.commands, cmd("edit.replaceAll", map[string]any{"text": find, "with": with, "matchCase": p.MatchCase, "wholeWord": p.WholeWord, "special": false}))
	}
	if len(list) > 1 {
		for _, t := range texts {
			if err := conflict(t, list, maxTracedText); err != nil {
				return plan{}, err
			}
		}
	}
	return out, nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// texts are the texts of every paragraph of the document: the body, tables,
// headers, footers, notes and text boxes, without tracked deletions.
func (m *model) texts() []string {
	var out []string
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, v := range t {
				if s, ok := v.(string); ok && k == "text" {
					out = append(out, liveText(s, t["runs"]))
					continue
				}
				walk(v)
			}
		case []any:
			for _, v := range t {
				walk(v)
			}
		}
	}
	for _, key := range []string{"body", "parts"} {
		if v, err := semantic(m.top[key]); err == nil {
			walk(v)
		}
	}
	return out
}

func planRewrite(m *model, raw json.RawMessage) (plan, error) {
	var p struct {
		Paragraph *int     `json:"paragraph"`
		Text      *string  `json:"text"`
		Runs      []string `json:"runs"`
		Expect    *string  `json:"expect"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return plan{}, err
	}
	if p.Paragraph == nil || (p.Text == nil) == (p.Runs == nil) {
		return plan{}, invalid("paragraph and either text or runs are required")
	}
	b, err := m.paragraph(*p.Paragraph)
	if err != nil {
		return plan{}, err
	}
	if b.hasObjects() || b.hasRevisions() {
		// The wrong tool, not a change this format cannot hold: the agent may go on with another one.
		r := craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"problem": "the paragraph holds pictures, fields, comments, notes or tracked changes that rewriting would remove"})
		r.Message = "rewrite_paragraph cannot rewrite this paragraph without removing something in it. Nothing was changed."
		r.Hint = "Change its words with replace_text and a new request_id. It replaces every occurrence in the document, so find a text that occurs only there. If that cannot make the change, tell the person."
		return plan{}, r
	}
	if p.Expect != nil && *p.Expect != b.Text {
		return plan{}, craftagent.Refuse(craftagent.ReasonVersionMoved, map[string]string{"problem": "the paragraph's text is not what was expected; read the document again"})
	}
	i := *p.Paragraph
	changes := []craftagent.Change{{Kind: "paragraph", Target: target(i), Count: 1}}
	if p.Text != nil {
		if !textOK(*p.Text, false) {
			return plan{}, invalid("text must be a single line")
		}
		if *p.Text == b.Text {
			return plan{}, nil
		}
		if len(b.Runs) > 1 {
			if b.runLens() == nil {
				return plan{}, lostFidelity("cannot identify the paragraph's formatting boundaries")
			}
			if b.runFormats() != nil {
				return plan{}, invalid("mixed formatting requires runs, one replacement per run from read_document")
			}
		}
		return plan{
			commands: []command{
				cmd("select.range", map[string]any{"anchor": pos(i, 0), "focus": pos(i, len(b.Text))}),
				cmd("text.insert", map[string]any{"text": *p.Text}),
			},
			changes: changes,
		}, nil
	}
	// One new text per formatting run, as read_document listed them: each run
	// keeps its own formatting (bold, italic, font, colour …). Written from the
	// last run back, so the offsets of the runs before it stay as read.
	lens := b.runLens()
	if lens == nil || len(p.Runs) != len(lens) {
		return plan{}, invalid("runs must give one text for each of the paragraph's " + strconv.Itoa(len(lens)) + " runs, in order, as read_document lists them")
	}
	same := true
	start := make([]int, len(lens))
	for k, off := 0, 0; k < len(lens); k++ {
		if !textOK(p.Runs[k], false) {
			return plan{}, invalid("each run's text must be a non-empty single line")
		}
		start[k] = off
		if p.Runs[k] != b.Text[off:off+lens[k]] {
			same = false
		}
		off += lens[k]
	}
	if same {
		return plan{}, nil
	}
	var commands []command
	for k := len(lens) - 1; k >= 0; k-- {
		if p.Runs[k] == b.Text[start[k]:start[k]+lens[k]] {
			continue
		}
		commands = append(commands,
			cmd("select.range", map[string]any{"anchor": pos(i, start[k]), "focus": pos(i, start[k]+lens[k])}),
			cmd("text.insert", map[string]any{"text": p.Runs[k]}))
	}
	return plan{commands: commands, changes: changes}, nil
}

func styleOK(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= maxStyle && textOK(s, false)
}

func planInsert(m *model, raw json.RawMessage) (plan, error) {
	var p struct {
		After *int   `json:"after"`
		Text  string `json:"text"`
		Style string `json:"style"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return plan{}, err
	}
	if p.After == nil || !textOK(p.Text, false) || (p.Style != "" && !styleOK(p.Style)) {
		return plan{}, invalid("after and a single line of text are required; style is a style name")
	}
	b, err := m.paragraph(*p.After)
	if err != nil {
		return plan{}, err
	}
	i := *p.After
	var styles []string
	commands := []command{
		cmd("caret.set", map[string]any{"pos": pos(i, len(b.Text))}),
		cmd("text.newParagraph", map[string]any{}),
		cmd("text.insert", map[string]any{"text": p.Text}),
	}
	if p.Style != "" {
		p.Style = m.styleName(p.Style)
		commands = append(commands, cmd("para.style", map[string]any{"style": p.Style}))
		styles = append(styles, p.Style)
	}
	return plan{commands: commands, styles: styles, changes: []craftagent.Change{{Kind: "paragraph_inserted", Target: target(i + 1), Count: 1}}}, nil
}

func planStyle(m *model, raw json.RawMessage) (plan, error) {
	var p struct {
		Paragraph *int   `json:"paragraph"`
		Style     string `json:"style"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return plan{}, err
	}
	if p.Paragraph == nil || !styleOK(p.Style) {
		return plan{}, invalid("paragraph and style are required")
	}
	if _, err := m.paragraph(*p.Paragraph); err != nil {
		return plan{}, err
	}
	i := *p.Paragraph
	name := m.styleName(p.Style)
	return plan{
		commands: []command{cmd("caret.set", map[string]any{"pos": pos(i, 0)}), cmd("para.style", map[string]any{"style": name})},
		styles:   []string{name},
		changes:  []craftagent.Change{{Kind: "paragraph_style", Target: target(i), Count: 1}},
	}, nil
}

func planFormat(m *model, raw json.RawMessage) (plan, error) {
	var p struct {
		Paragraph  *int    `json:"paragraph"`
		Text       *string `json:"text"`
		Occurrence int     `json:"occurrence"`
		Bold       *bool   `json:"bold"`
		Italic     *bool   `json:"italic"`
		Underline  *bool   `json:"underline"`
		Strike     *bool   `json:"strike"`
		Highlight  *string `json:"highlight"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return plan{}, err
	}
	if p.Paragraph == nil {
		return plan{}, invalid("paragraph is required")
	}
	props := map[string]any{}
	if p.Bold != nil {
		props["bold"] = *p.Bold
	}
	if p.Italic != nil {
		props["italic"] = *p.Italic
	}
	if p.Underline != nil {
		props["underline"] = map[bool]string{true: "single", false: "none"}[*p.Underline]
	}
	if p.Strike != nil {
		props["strike"] = *p.Strike
	}
	if p.Highlight != nil {
		switch *p.Highlight {
		case "none", "yellow", "brightGreen", "turquoise", "pink", "blue", "red", "green", "gray25":
			props["highlight"] = *p.Highlight
		default:
			return plan{}, invalid("unknown highlight")
		}
	}
	if len(props) == 0 {
		return plan{}, invalid("name at least one format")
	}
	b, err := m.paragraph(*p.Paragraph)
	if err != nil {
		return plan{}, err
	}
	i := *p.Paragraph
	start, end := 0, len(b.Text)
	if p.Text != nil {
		if !textOK(*p.Text, false) || len(*p.Text) > maxFind {
			return plan{}, invalid("text must be 1 to 1000 characters")
		}
		n := max(p.Occurrence, 1)
		from := 0
		start = -1
		for k := 0; k < n; k++ {
			at := strings.Index(b.Text[from:], *p.Text)
			if at < 0 {
				return plan{}, invalid("the paragraph does not contain that text that many times")
			}
			start = from + at
			from = start + len(*p.Text)
		}
		end = start + len(*p.Text)
	}
	if start >= end {
		return plan{}, invalid("nothing to format in an empty paragraph")
	}
	return plan{
		commands: []command{
			cmd("select.range", map[string]any{"anchor": pos(i, start), "focus": pos(i, end)}),
			cmd("format.set", map[string]any{"props": props}),
		},
		changes: []craftagent.Change{{Kind: "text_format", Target: target(i), Count: 1}},
	}, nil
}

func planList(m *model, raw json.RawMessage) (plan, error) {
	var p struct {
		Paragraph *int   `json:"paragraph"`
		Kind      string `json:"kind"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return plan{}, err
	}
	if p.Paragraph == nil {
		return plan{}, invalid("paragraph is required")
	}
	if _, err := m.paragraph(*p.Paragraph); err != nil {
		return plan{}, err
	}
	var c command
	switch p.Kind {
	case "bullet":
		c = cmd("para.bullets", map[string]any{})
	case "numbered":
		c = cmd("para.numbering", map[string]any{})
	case "none":
		c = cmd("para.bullets", map[string]any{"off": true})
	default:
		return plan{}, invalid("kind is bullet, numbered or none")
	}
	i := *p.Paragraph
	return plan{
		commands: []command{cmd("caret.set", map[string]any{"pos": pos(i, 0)}), c},
		changes:  []craftagent.Change{{Kind: "list", Target: target(i), Count: 1}},
	}, nil
}

type newPageParams struct {
	Paragraph *int  `json:"paragraph"`
	Enabled   *bool `json:"enabled"`
}

// decode returns the paragraph and whether it is to start on a new page.
func (p *newPageParams) decode(raw json.RawMessage) (int, bool, error) {
	if err := decodeParams(raw, p); err != nil {
		return 0, false, err
	}
	if p.Paragraph == nil {
		return 0, false, invalid("paragraph is required")
	}
	return *p.Paragraph, p.Enabled == nil || *p.Enabled, nil
}

func planNewPage(m *model, raw json.RawMessage) (plan, error) {
	i, on, err := new(newPageParams).decode(raw)
	if err != nil {
		return plan{}, err
	}
	if _, err := m.paragraph(i); err != nil {
		return plan{}, err
	}
	return plan{
		// The value is always sent: without it the engine toggles.
		commands: []command{cmd("caret.set", map[string]any{"pos": pos(i, 0)}), cmd("para.pageBreakBefore", map[string]any{"value": on})},
		changes:  []craftagent.Change{{Kind: "page_break_before", Target: target(i), Count: 1}},
	}, nil
}

func planTable(m *model, raw json.RawMessage) (plan, error) {
	var p struct {
		After  *int       `json:"after"`
		Rows   [][]string `json:"rows"`
		Header bool       `json:"header"`
	}
	if err := decodeParams(raw, &p); err != nil {
		return plan{}, err
	}
	if p.After == nil || len(p.Rows) == 0 || len(p.Rows) > maxTableRows {
		return plan{}, invalid("after and 1 to 200 rows are required")
	}
	if _, err := tableSize(p.Rows); err != nil {
		return plan{}, err
	}
	b, err := m.paragraph(*p.After)
	if err != nil {
		return plan{}, err
	}
	params, warnings := m.tableParams(p.Rows, p.Header)
	i := *p.After
	return plan{
		commands: []command{cmd("caret.set", map[string]any{"pos": pos(i, len(b.Text))}), cmd("insert.spreadsheet", params)},
		changes:  []craftagent.Change{{Kind: "table", Target: target(i + 1), Count: len(p.Rows)}},
		warnings: warnings,
	}, nil
}

// tableSize checks a table's rows and returns the bytes of text they hold.
func tableSize(rows [][]string) (int, error) {
	if len(rows) == 0 || len(rows) > maxTableRows {
		return 0, invalid("1 to 200 rows are required")
	}
	width, total := len(rows[0]), 0
	for _, row := range rows {
		if len(row) == 0 || len(row) != width || width > maxTableCols {
			return 0, invalid("every row needs the same 1 to 20 cells")
		}
		for _, cell := range row {
			if !textOK(cell, true) {
				return 0, invalid("a cell is a single line of text")
			}
			total += len(cell)
		}
	}
	if total > maxText {
		return 0, invalid("the table holds too much text")
	}
	return total, nil
}

// tableParams are insert.spreadsheet's params for rows.
func (m *model) tableParams(rows [][]string, header bool) (map[string]any, []string) {
	params := map[string]any{"values": rows, "header": header}
	// The pinned engine's default style (Grid Table 1 Light) is refused in a
	// file that lacks it until the upstream fix ships (patch 58d51a54); name
	// a table style the file has instead.
	if !m.hasStyle("GridTable1Light") && m.hasStyle("TableGrid") {
		params["style"] = "TableGrid"
		return params, []string{"table style Table Grid: the file has no Grid Table 1 Light"}
	}
	return params, nil
}

// read_document

type readParams struct {
	Start int `json:"start"`
	Limit int `json:"limit"`
}

func parseRead(raw json.RawMessage) (readParams, error) {
	var p readParams
	if err := decodeParams(raw, &p); err != nil {
		return p, err
	}
	if p.Start < 0 || p.Limit < 0 || p.Limit > maxReadBlocks {
		return p, invalid("start ≥ 0 and limit 1 to 200")
	}
	if p.Limit == 0 {
		p.Limit = 100
	}
	return p, nil
}

// readResult cuts the engine's inspect output to the blocks asked for, with
// only the fields an agent needs to name a paragraph.
// readResult shapes inspect's output for the agent; runs are the formatting
// runs of paragraphs whose runs differ (rewrite_paragraph's runs), tables the
// texts of the tables.
func readResult(inspected []byte, p readParams, dropped []mooring.WordDroppedMarkup, runs map[int][]map[string]any, tables map[int]*readTable, tracked bool) (json.RawMessage, error) {
	var doc struct {
		Blocks []struct {
			Index int    `json:"index"`
			Type  string `json:"type"`
			Style string `json:"style,omitempty"`
			Text  string `json:"text"`
			Len   int    `json:"len,omitempty"`
		} `json:"blocks"`
		Pages    int `json:"pages"`
		Comments int `json:"comments"`
	}
	if json.Unmarshal(bytes.TrimSpace(inspected), &doc) != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	type outBlock struct {
		ParagraphNumber int              `json:"paragraph_number,omitempty"`
		Index           int              `json:"index"`
		Type            string           `json:"type"`
		Style           string           `json:"style,omitempty"`
		Text            string           `json:"text"`
		Truncated       bool             `json:"truncated,omitempty"`
		Runs            []map[string]any `json:"runs,omitempty"`
		*readTable                       // a table's rows
	}
	blocks := []outBlock{}
	// Count across the entire document, even on a later page of results.
	number := 0
	for _, b := range doc.Blocks {
		isParagraph := b.Type == "paragraph" || b.Type == "para"
		if isParagraph {
			number++
		}
		if b.Index < p.Start || len(blocks) >= p.Limit {
			continue
		}
		o := outBlock{Index: b.Index, Type: b.Type, Style: b.Style, Text: b.Text}
		if isParagraph {
			o.ParagraphNumber = number
		}
		if len(o.Text) > maxReadText {
			cut := maxReadText
			for cut > 0 && !utf8.RuneStart(o.Text[cut]) {
				cut--
			}
			o.Text, o.Truncated = o.Text[:cut], true
		}
		if !o.Truncated {
			o.Runs = runs[b.Index]
		}
		o.readTable = tables[b.Index]
		blocks = append(blocks, o)
	}
	out := map[string]any{"total": len(doc.Blocks), "pages": doc.Pages, "comments": doc.Comments, "blocks": blocks}
	if len(dropped) > 0 {
		// Said before the agent plans a change it would be refused.
		out["import_dropped"] = importDroppedDetail(dropped)
		out["writable"] = false
	}
	if tracked {
		out["track_changes"] = "on: an edit of the text would be recorded as a tracked change, which an agent can't save yet, and is refused. What saves, without being marked as a change: a table with insert_table, and page_header, page_footer and page_number of insert_blocks sent without blocks. For any other change tell the person first; they can turn Track Changes off on the Review tab and save."
	}
	return json.Marshal(out)
}
