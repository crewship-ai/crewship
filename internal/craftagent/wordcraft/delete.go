package wordcraft

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

type deleteParams struct {
	First       *int    `json:"first"`
	Last        *int    `json:"last"`
	Expect      *string `json:"expect"`
	ExpectLast  *string `json:"expect_last"`
	WithObjects bool    `json:"with_objects"`
}

// deletion is what a delete_blocks call takes out: the blocks first to last,
// and in them the pictures and bookmarks a reading of the text does not show.
type deletion struct {
	first, last int
	hidden      []string
}

// readAs: the agent sends back the text as read_document showed it, which is
// cut at limit and may leave out the place of an object. The mark of the cut
// can be left out too, but not an ellipsis of the text's own.
func readAs(sent, text string, limit int) bool {
	plain := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\ufffc", "")) }
	if len(text) <= limit {
		return plain(sent) == plain(text)
	}
	shown := cut(text, limit)
	return plain(sent) == plain(text) || plain(sent) == plain(shown) || plain(sent) == plain(strings.TrimSuffix(shown, "…"))
}

// notAsRead refuses a call whose expected text is not there, with the text
// that is: the numbers of the call come from an older reading.
func notAsRead(where, current string) error {
	return craftagent.Refuse(craftagent.ReasonVersionMoved, map[string]string{"problem": where + " does not hold the text you expect, so the numbers may be from an earlier reading; read the document again", "current": current})
}

// lead is the text that names a block: a paragraph's own, a table's first cell.
func (b *block) lead() (text string, limit int) {
	if b.Kind != "table" {
		return b.Text, maxReadText
	}
	if len(b.Rows) == 0 {
		return "", maxReadCell
	}
	return b.Rows[0].lead(), maxReadCell
}

func (r tableRow) lead() string {
	if len(r.Cells) == 0 {
		return ""
	}
	return r.Cells[0].text()
}

// deleteRange reads and checks a delete_blocks call against the base: the
// blocks first to last may go, and what stays is still a document.
func deleteRange(m *model, raw json.RawMessage) (deletion, error) {
	var p deleteParams
	if err := decodeParams(raw, &p); err != nil {
		return deletion{}, err
	}
	if p.First == nil {
		return deletion{}, invalid("first is required")
	}
	first, last := *p.First, *p.First
	if p.Last != nil {
		last = *p.Last
	}
	if first < 0 || last < first || last >= len(m.body) {
		return deletion{}, invalid(fmt.Sprintf("first and last are blocks from 0 to %d, in order", len(m.body)-1))
	}
	if p.Expect == nil || last > first && p.ExpectLast == nil {
		return deletion{}, invalid("expect is required, the text of the first block as you read it, and expect_last, the same of the last one, when there are several; of a table the text of its first cell")
	}
	for _, end := range []struct {
		at   int
		sent *string
	}{{first, p.Expect}, {last, p.ExpectLast}} {
		if end.sent == nil {
			continue
		}
		if text, limit := m.body[end.at].lead(); !readAs(*end.sent, text, limit) {
			return deletion{}, notAsRead("block "+strconv.Itoa(end.at), cut(text, limit))
		}
	}
	found := contents{open: map[bookmark]int{}}
	refuse := func(i int, why string) error {
		return craftagent.Refuse(craftagent.ReasonNotSavable, map[string]string{"problem": fmt.Sprintf("block %d %s", i, why)})
	}
	for i := first; i <= last; i++ {
		b := &m.body[i]
		if b.Kind != "para" && b.Kind != "table" {
			return deletion{}, refuse(i, "is not a paragraph or a table")
		}
		if b.endsSection() {
			return deletion{}, refuse(i, "ends a section with its own page setup, header or footer")
		}
		if why := found.take(b, i); why != "" {
			return deletion{}, refuse(i, why)
		}
	}
	for _, open := range found.open {
		if open != 0 {
			return deletion{}, refuse(first, "to "+strconv.Itoa(last)+" hold only one end of a bookmark")
		}
	}
	// Word needs a paragraph at the end and between two tables. The deleted
	// text is joined to a neighbour, which has to be a paragraph.
	above := !m.joins(first)
	below := last == len(m.body)-1 || m.body[last+1].Kind == "table"
	if above && below {
		return deletion{}, invalid("a paragraph has to stay here: it is the only one, or it stands beside a table or the end of a section. Leave one paragraph out of the range")
	}
	if len(found.names) > 0 && !p.WithObjects {
		return deletion{}, craftagent.Refuse(craftagent.ReasonInvalid, map[string]any{
			"param":        "with_objects",
			"problem":      "the blocks also hold what their text does not show. If it should go too, send with_objects true; if the person did not speak of it, ask them first",
			"would_remove": found.names,
		})
	}
	return deletion{first, last, found.names}, nil
}

// joins: the paragraph before block i can take in what follows it. One that
// ends a section can't: its page setup would move.
func (m *model) joins(i int) bool {
	return i > 0 && m.body[i-1].Kind == "para" && !m.body[i-1].endsSection()
}

func (b *block) endsSection() bool { return len(b.Section) > 0 && string(b.Section) != "null" }

// bookmark is what the start and the end of one have in common.
type bookmark struct{ name, id string }

// contents collects the objects of the blocks to delete.
type contents struct {
	open  map[bookmark]int // each needs its start and its end in the range
	names []string         // the pictures and bookmarks, for the agent
}

// maxNamed bounds the objects a refusal or a warning lists.
const maxNamed = 50

func (c *contents) name(what string) {
	if len(c.names) < maxNamed {
		c.names = append(c.names, what)
	} else if len(c.names) == maxNamed {
		c.names = append(c.names, "and more")
	}
}

// take notes what is in block at, in a table's cells and the tables in them
// too, or says what there belongs to a part outside the block that would be
// left without its place.
func (c *contents) take(b *block, at int) string {
	if b.hasRevisions() {
		return "holds tracked changes"
	}
	for _, raw := range b.Objects {
		var o struct {
			Type string          `json:"type"`
			Name string          `json:"name"`
			Alt  string          `json:"alt"`
			ID   json.RawMessage `json:"id"`
		}
		if json.Unmarshal(raw, &o) != nil {
			return "holds an object that can't be read"
		}
		mark := bookmark{o.Name, string(o.ID)}
		switch o.Type {
		case "image":
			what := "a picture"
			if o.Alt != "" {
				what += " " + strconv.Quote(cut(o.Alt, 80))
			}
			c.name(what + " in block " + strconv.Itoa(at))
		case "bookmarkStart":
			c.open[mark]++
			c.name("the bookmark " + strconv.Quote(cut(o.Name, 80)) + " in block " + strconv.Itoa(at))
		case "bookmarkEnd":
			c.open[mark]--
		default:
			return "holds a comment, note, field or other object that belongs to more than this place"
		}
	}
	if len(b.Objects) == 0 && strings.ContainsRune(b.Text, '\ufffc') {
		return "holds an object that can't be identified"
	}
	for _, row := range b.Rows {
		for _, cell := range row.Cells {
			for i := range cell.Blocks {
				if why := c.take(&cell.Blocks[i].block, at); why != "" {
					return why
				}
			}
		}
	}
	return ""
}

func planDelete(m *model, raw json.RawMessage) (plan, error) {
	d, err := deleteRange(m, raw)
	if err != nil {
		return plan{}, err
	}
	first, last := d.first, d.last
	var p plan
	add := func(name string, params map[string]any) { p.commands = append(p.commands, cmd(name, params)) }
	// The tables first, from the last one up; what is left is paragraphs.
	var left []int
	for i := last; i >= first; i-- {
		if m.body[i].Kind == "table" {
			add("caret.set", map[string]any{"pos": map[string]any{"story": "body", "path": []int{i, 0, 0, 0}, "off": 0}})
			add("table.deleteTable", map[string]any{})
			continue
		}
		left = append(left, i)
	}
	if n := len(left); n > 0 {
		end := pos(first+n-1, len(m.body[left[0]].Text))
		if m.joins(first) {
			// From the end of the paragraph before, so that it and the one
			// after keep their own style.
			add("select.range", map[string]any{"anchor": pos(first-1, len(m.body[first-1].Text)), "focus": end})
			add("text.delete", map[string]any{})
		} else {
			// Nothing before to start from: empty the paragraphs, then join
			// the empty one to the next, which keeps its style.
			if n > 1 || m.body[left[0]].Text != "" {
				add("select.range", map[string]any{"anchor": pos(first, 0), "focus": end})
				add("text.delete", map[string]any{})
			} else {
				add("caret.set", map[string]any{"pos": pos(first, 0)})
			}
			add("text.delete", map[string]any{})
		}
	}
	if len(d.hidden) > 0 {
		p.warnings = []string{"deleted with the text: " + strings.Join(d.hidden, ", ") + ". A table of contents or a reference to a deleted bookmark needs updating in Word"}
	}
	p.changes = []craftagent.Change{{Kind: "blocks_deleted", Target: target(first), Count: last - first + 1}}
	return p, nil
}

// verifyDelete is the whole rule for the body after delete_blocks: it is the
// base's without the blocks named, every other block exactly as it was.
func verifyDelete(params json.RawMessage, base, candidate []byte) error {
	a, err := parseModel(base)
	if err != nil {
		return lostFidelity("base unreadable")
	}
	b, err := parseModel(candidate)
	if err != nil {
		return lostFidelity("result unreadable")
	}
	d, err := deleteRange(a, params)
	if err != nil {
		return err
	}
	bodies := make([][]any, 2)
	for i, m := range []*model{a, b} {
		d := json.NewDecoder(bytes.NewReader(m.top["body"]))
		d.UseNumber()
		if d.Decode(&bodies[i]) != nil {
			return lostFidelity("body unreadable")
		}
	}
	want := append(append([]any{}, bodies[0][:d.first]...), bodies[0][d.last+1:]...)
	if len(want) != len(bodies[1]) {
		return lostFidelity("the number of blocks is not the one asked for")
	}
	for i := range want {
		if !reflect.DeepEqual(want[i], bodies[1][i]) {
			return lostFidelity(fmt.Sprintf("block %d, which stays, changed", i))
		}
	}
	return nil
}
