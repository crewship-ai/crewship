package wordcraft

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// model is the part of WordCraft's native document (crates/doc, serde) the
// adapter reads: the body's blocks in the engine's order (document.inspect
// numbers them the same way) and the style ids.
type model struct {
	top    map[string]json.RawMessage
	body   []block
	styles map[string]bool
	// styleList is every style, in the file's order.
	styleList []style
}

type block struct {
	Kind    string            `json:"kind"`
	Text    string            `json:"text"`
	Runs    []json.RawMessage `json:"runs"`
	Objects []json.RawMessage `json:"objects"`
	Rows    []tableRow        `json:"rows"` // a table's
	// Section is the page setup of the section the paragraph ends.
	Section json.RawMessage `json:"section"`
}

// runLens is the byte length of each of the paragraph's runs, or nil when
// they don't add up to its text (then runs can't be addressed one by one).
func (b *block) runLens() []int {
	lens := make([]int, 0, len(b.Runs))
	total := 0
	for _, r := range b.Runs {
		var run struct {
			Len *int `json:"len"`
		}
		if json.Unmarshal(r, &run) != nil || run.Len == nil || *run.Len <= 0 || *run.Len > len(b.Text)-total {
			return nil
		}
		lens = append(lens, *run.Len)
		total += *run.Len
	}
	if len(lens) == 0 || total != len(b.Text) {
		return nil
	}
	for k, off := 0, 0; k < len(lens); k++ {
		if !utf8.ValidString(b.Text[off : off+lens[k]]) {
			return nil
		}
		off += lens[k]
	}
	return lens
}

// runFormats lists a paragraph's runs with their text and character formatting,
// for read_document: only when there are several and they differ.
func (b *block) runFormats() []map[string]any {
	lens := b.runLens()
	if len(lens) < 2 {
		return nil
	}
	out := make([]map[string]any, 0, len(lens))
	differ := false
	var first string
	for k, off := 0, 0; k < len(lens); k++ {
		var run struct {
			Props map[string]json.RawMessage `json:"props"`
		}
		_ = json.Unmarshal(b.Runs[k], &run)
		item := map[string]any{"text": b.Text[off : off+lens[k]]}
		props, _ := json.Marshal(run.Props)
		if k == 0 {
			first = string(props)
		} else if string(props) != first {
			differ = true
		}
		if len(run.Props) > 0 {
			item["format"] = run.Props
		}
		out = append(out, item)
		off += lens[k]
	}
	if !differ {
		return nil
	}
	return out
}

// formatSequence compares decoded properties, including nested colours.
// The engine can pretty-print a compact input or merge adjacent identical
// runs. Text lengths may change, but each distinct style must stay in order.
func (b *block) formatSequence() ([]map[string]any, bool) {
	if len(b.Runs) > 0 && b.runLens() == nil {
		return nil, false
	}
	var styles []map[string]any
	for _, raw := range b.Runs {
		var run struct {
			Props json.RawMessage `json:"props"`
		}
		if json.Unmarshal(raw, &run) != nil {
			return nil, false
		}
		props := map[string]any{}
		if len(run.Props) > 0 && string(run.Props) != "null" {
			value, err := semantic(run.Props)
			m, ok := value.(map[string]any)
			if err != nil || !ok {
				return nil, false
			}
			props = m
		}
		if len(styles) == 0 || !reflect.DeepEqual(styles[len(styles)-1], props) {
			styles = append(styles, props)
		}
	}
	if len(styles) == 1 && len(styles[0]) == 0 {
		return nil, true
	}
	return styles, true
}

// hasObjects: a paragraph's inline objects (pictures, fields, bookmarks,
// comment anchors, note references) stand in its text as U+FFFC.
func (b *block) hasObjects() bool {
	return len(b.Objects) > 0 || bytes.ContainsRune([]byte(b.Text), '\ufffc')
}

// hasRevisions: a run carries tracked-change bookkeeping.
func (b *block) hasRevisions() bool {
	for _, r := range b.Runs {
		var run struct {
			Props map[string]json.RawMessage `json:"props"`
		}
		if json.Unmarshal(r, &run) != nil {
			return true
		}
		for _, k := range []string{"ins", "del", "fmtChange", "moveFrom", "moveTo"} {
			if _, ok := run.Props[k]; ok {
				return true
			}
		}
	}
	return false
}

// tracksChanges: the person has Track Changes on.
func (m *model) tracksChanges() bool {
	var settings struct {
		TrackChanges bool `json:"trackChanges"`
	}
	return json.Unmarshal(m.top["settings"], &settings) == nil && settings.TrackChanges
}

// recordedChange: Track Changes is on in base and the engine recorded what it
// did as a tracked change, next to every one that was there. Headers, footers,
// page numbers and tables of insert_table it does not record.
func recordedChange(base, result []byte) bool {
	a, errA := parseModel(base)
	b, errB := parseModel(result)
	if errA != nil || errB != nil || !a.tracksChanges() {
		return false
	}
	was, now := a.list("revisions"), b.list("revisions")
	return len(now) > len(was) && keepsList(was, now, func(x, y any) bool { return reflect.DeepEqual(x, y) })
}

// onlyRecorded: a tracked change is all that keeps the result from being
// saved, as far as the parts besides the body's text show. Every field is as it
// was; one the tool may change can have gained entries (a picture, a list's
// numbering), and replace_text can have changed the text of headers and notes.
// It looks at all of them: verify stops at the first difference it meets.
func onlyRecorded(tool string, base, result []byte) bool {
	if !recordedChange(base, result) {
		return false
	}
	a, errA := parseModel(base)
	b, errB := parseModel(result)
	if errA != nil || errB != nil {
		return false
	}
	for key := range union(a.top, b.top) {
		if key == "core" || key == "body" || key == "revisions" || equalJSON(a.top[key], b.top[key]) {
			continue
		}
		if !slices.Contains(mayChange[tool], key) {
			return false
		}
		if len(a.top[key]) == 0 {
			continue
		}
		x, errX := semantic(a.top[key])
		y, errY := semantic(b.top[key])
		if errX != nil || errY != nil || !keeps(x, y, tool == "replace_text") {
			return false
		}
	}
	return true
}

func (m *model) list(key string) []any {
	v, _ := semantic(m.top[key])
	list, _ := v.([]any)
	return list
}

// keeps reports whether everything in a is still in b, which may hold more.
// With text, the texts and runs of paragraphs may differ.
func keeps(a, b any, text bool) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range x {
			if text && (k == "text" || k == "runs") {
				continue
			}
			if w, ok := y[k]; !ok || !keeps(v, w, text) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		return ok && keepsList(x, y, func(v, w any) bool { return keeps(v, w, text) })
	}
	return reflect.DeepEqual(a, b)
}

// keepsList reports whether the entries of a are in b, in the same order.
func keepsList(a, b []any, same func(x, y any) bool) bool {
	for _, y := range b {
		if len(a) > 0 && same(a[0], y) {
			a = a[1:]
		}
	}
	return len(a) == 0
}

func (m *model) hasStyle(id string) bool { return m.styles[id] }

func parseModel(raw []byte) (*model, error) {
	m := &model{styles: map[string]bool{}}
	if len(raw) > MaxDocumentBytes {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if err := json.Unmarshal(raw, &m.top); err != nil || m.top == nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if body, ok := m.top["body"]; ok {
		if err := json.Unmarshal(body, &m.body); err != nil {
			return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
		}
	}
	var styles struct {
		Styles []style `json:"styles"`
	}
	if raw, ok := m.top["styles"]; ok && json.Unmarshal(raw, &styles) == nil {
		for _, s := range styles.Styles {
			m.styles[s.ID] = true
		}
		m.styleList = styles.Styles
	}
	return m, nil
}

// alwaysKept are native fields no tool of this adapter may change: embedded
// pictures and the source parts WordCraft keeps verbatim for the .docx
// (custom XML, macros, embedded objects, glossary …), and the record of what
// the import left out (importDropped).
var alwaysKept = []string{"media", "passthrough", "importDropped"}

// mayChange is, per tool, the native fields besides the body the engine may
// change. "core" (modified, revision, last modified by) always may.
var mayChange = map[string][]string{
	"replace_text":        {"parts"}, // headers, footers, notes, text boxes
	"rewrite_paragraph":   nil,
	"insert_paragraph":    {"styles"}, // a built-in paragraph style the file lacked
	"set_paragraph_style": {"styles"},
	"format_text":         nil,
	"set_list":            {"numbering", "styles"},
	"start_on_new_page":   nil,
	"insert_blocks":       {"numbering", "styles", "parts", "lastSection", "media"}, // new entries and the page asked for only (verifyBlocks)
	"edit_table":          nil,
	"delete_blocks":       nil,
	"insert_table":        {"styles"}, // a built-in table style the file lacked
}

func semantic(raw json.RawMessage) (any, error) {
	var v any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	err := d.Decode(&v)
	return v, err
}

func equalJSON(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	va, err1 := semantic(a)
	vb, err2 := semantic(b)
	return err1 == nil && err2 == nil && reflect.DeepEqual(va, vb)
}

// compareKept is the adapter's own report after a run: whether the engine
// changed nothing that counts (only "core"), and what it dropped of the
// fields every tool keeps.
func compareKept(base, result []byte) (bool, []craftagent.Loss, error) {
	a, err := parseModel(base)
	if err != nil {
		return false, nil, err
	}
	b, err := parseModel(result)
	if err != nil {
		return false, nil, err
	}
	var losses []craftagent.Loss
	for _, key := range alwaysKept {
		losses = append(losses, lostEntries(key, a.top[key], b.top[key])...)
	}
	same := true
	for key := range union(a.top, b.top) {
		if key != "core" && !equalJSON(a.top[key], b.top[key]) {
			same = false
		}
	}
	return same, losses, nil
}

// lostEntries names each entry of a keyed native field (media, passthrough)
// that is missing or different in the result; a field that is a list
// (importDropped) is one entry.
func lostEntries(field string, base, result json.RawMessage) []craftagent.Loss {
	if len(base) == 0 {
		return nil
	}
	if t := bytes.TrimSpace(base); len(t) > 0 && t[0] == '[' {
		if !equalJSON(base, result) {
			return []craftagent.Loss{{Part: field, Reason: "changed"}}
		}
		return nil
	}
	var a, b map[string]json.RawMessage
	if json.Unmarshal(base, &a) != nil {
		return []craftagent.Loss{{Part: field, Reason: "unreadable"}}
	}
	_ = json.Unmarshal(result, &b)
	var out []craftagent.Loss
	for k, v := range a {
		if w, ok := b[k]; !ok {
			out = append(out, craftagent.Loss{Part: field + ":" + k, Reason: "dropped"})
		} else if !equalJSON(v, w) {
			out = append(out, craftagent.Loss{Part: field + ":" + k, Reason: "changed"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Part < out[j].Part })
	return out
}

func union(a, b map[string]json.RawMessage) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// objectsOf collects every inline object of the body, tables' cells included,
// as canonical JSON: a write may move none out of the document.
func objectsOf(body json.RawMessage) (map[string]int, error) {
	v, err := semantic(body)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			if objs, ok := t["objects"].([]any); ok {
				for _, o := range objs {
					raw, _ := json.Marshal(o)
					out[string(raw)]++
				}
			}
			for k, v := range t {
				if k != "objects" {
					walk(v)
				}
			}
		case []any:
			for _, v := range t {
				walk(v)
			}
		}
	}
	walk(v)
	return out, nil
}

func lostFidelity(problem string) error {
	return craftagent.Refuse(craftagent.ReasonLostFidelity, map[string]string{"problem": problem})
}

// verify is the host's independent check of an engine result, from the two
// native documents alone, per tool:
//   - media and passthrough are unchanged, and every field the tool has no
//     business with (settings, sections, comments, footnote separators …) is
//     semantically equal;
//   - every inline object of the body (pictures, fields, bookmarks, comment
//     anchors, note references) is still there;
//   - the body changed only as the tool can: one paragraph for the
//     one-paragraph tools, one block more for insert_paragraph, one table
//     (and the paragraph Word keeps after it) for insert_table, and blocks of
//     the same kind for replace_text.
func verify(tool string, base, candidate []byte) error {
	allowed, ok := mayChange[tool]
	if !ok {
		return craftagent.Refuse(craftagent.ReasonUnknownTool, nil)
	}
	a, err := parseModel(base)
	if err != nil {
		return lostFidelity("base unreadable")
	}
	b, err := parseModel(candidate)
	if err != nil {
		return lostFidelity("result unreadable")
	}
	free := map[string]bool{"core": true, "body": true}
	for _, k := range allowed {
		free[k] = true
	}
	for key := range union(a.top, b.top) {
		if !free[key] && !equalJSON(a.top[key], b.top[key]) {
			return lostFidelity("the engine changed " + key)
		}
	}
	for _, key := range alwaysKept {
		if !free[key] && !equalJSON(a.top[key], b.top[key]) {
			return lostFidelity("the engine changed " + key)
		}
	}
	if tool == "delete_blocks" {
		return nil // verifyDelete compares the whole body with the request
	}
	before, err1 := objectsOf(a.top["body"])
	after, err2 := objectsOf(b.top["body"])
	if tool == "insert_blocks" { // the new ones are verifyBlocks's
		for o, n := range before {
			if after[o] >= n {
				after[o] = n
			}
		}
		for o := range after {
			if before[o] == 0 {
				delete(after, o)
			}
		}
	}
	if err1 != nil || err2 != nil || !reflect.DeepEqual(before, after) {
		return lostFidelity("an inline object (picture, field, bookmark, comment, note) changed")
	}
	var ab, bb []json.RawMessage
	if json.Unmarshal(a.top["body"], &ab) != nil || json.Unmarshal(b.top["body"], &bb) != nil {
		return lostFidelity("body unreadable")
	}
	switch tool {
	case "insert_blocks":
		return nil // verifyBlocks compares the whole body with the request
	case "insert_paragraph":
		return insertedOnly(ab, bb, a.body, b.body, []string{"para"})
	case "insert_table":
		if err := insertedOnly(ab, bb, a.body, b.body, []string{"table"}); err == nil {
			return nil
		}
		return insertedOnly(ab, bb, a.body, b.body, []string{"table", "para"})
	}
	if len(ab) != len(bb) {
		return lostFidelity("the number of blocks changed")
	}
	changed := 0
	for i := range ab {
		if equalJSON(ab[i], bb[i]) {
			continue
		}
		changed++
		if tool == "rewrite_paragraph" {
			before, ok := a.body[i].formatSequence()
			after, valid := b.body[i].formatSequence()
			if !ok || !valid || !reflect.DeepEqual(before, after) {
				return lostFidelity("rewriting changed a run's formatting")
			}
		}
		if a.body[i].Kind != b.body[i].Kind {
			return lostFidelity("a block changed kind")
		}
	}
	if tool != "replace_text" && changed > 1 {
		return lostFidelity("more than the named paragraph changed")
	}
	return nil
}

// insertedOnly accepts a body that is the base with blocks of kinds inserted
// at one place. The paragraph right before them is the one the caret was in:
// the engine may rewrite its paragraph mark when it splits it at its end, but
// never its text.
func insertedOnly(ab, bb []json.RawMessage, am, bm []block, kinds []string) error {
	k := len(kinds)
	if len(bb) != len(ab)+k {
		return lostFidelity("the number of blocks changed unexpectedly")
	}
	prefix := 0
	for prefix < len(ab) && equalJSON(ab[prefix], bb[prefix]) {
		prefix++
	}
	suffix := 0
	for suffix < len(ab) && equalJSON(ab[len(ab)-1-suffix], bb[len(bb)-1-suffix]) {
		suffix++
	}
	for s := 0; s <= len(ab); s++ {
		before := s <= prefix || (s == prefix+1 && am[prefix].Kind == "para" && bm[prefix].Kind == "para" && am[prefix].Text == bm[prefix].Text)
		if !before || len(ab)-s > suffix {
			continue
		}
		fits := true
		for j, kind := range kinds {
			if bm[s+j].Kind != kind {
				fits = false
			}
		}
		if fits {
			return nil
		}
	}
	return lostFidelity("the body changed beyond the inserted block")
}

// verifyNewPage is the further rule of start_on_new_page: the named paragraph
// holds the value asked for, and that property is all that differs in the body.
func verifyNewPage(params json.RawMessage, base, candidate []byte) error {
	at, on, err := new(newPageParams).decode(params)
	if err != nil {
		return err
	}
	bodies := make([][]map[string]any, 2)
	for i, document := range [][]byte{base, candidate} {
		m, err := parseModel(document)
		if err != nil {
			return lostFidelity("document unreadable")
		}
		d := json.NewDecoder(bytes.NewReader(m.top["body"]))
		d.UseNumber()
		if d.Decode(&bodies[i]) != nil {
			return lostFidelity("body unreadable")
		}
	}
	if len(bodies[0]) != len(bodies[1]) || at < 0 || at >= len(bodies[0]) {
		return lostFidelity("the number of blocks changed")
	}
	// Off has to be written too: left out, the paragraph's style would decide.
	if props, _ := bodies[1][at]["props"].(map[string]any); props[pageBreakBefore] != on {
		return lostFidelity("the paragraph does not have the page setting asked for")
	}
	for _, body := range bodies {
		props, _ := body[at]["props"].(map[string]any)
		delete(props, pageBreakBefore)
		if len(props) == 0 {
			delete(body[at], "props") // the engine writes no properties as none
		}
	}
	if !reflect.DeepEqual(bodies[0], bodies[1]) {
		return lostFidelity("more than the paragraph's page setting changed")
	}
	return nil
}

// pageBreakBefore is the native document's paragraph property.
const pageBreakBefore = "pageBreakBefore"
