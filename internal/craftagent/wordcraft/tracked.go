package wordcraft

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// With Track Changes on the engine records an edit of the text: what goes stays
// in the paragraph as a run marked del, what comes is a run marked ins, and the
// mark is the number of an entry of revisions, which has the author. The tools
// here save such an edit. The host proves two things from the documents alone:
// rejecting what this edit has marked gives back the document there was, with
// every change that waited in it, and accepting it gives the text the call
// asked for. A name does not tell whose an earlier change is: it can be of an
// earlier edit, of another agent or of a person called the same.

// tracked are the tools whose edit is saved as a tracked change.
var tracked = map[string]bool{"replace_text": true, "rewrite_paragraph": true}

// trackedNote goes with the answer of such an edit.
func trackedNote(author string) string {
	return "Track Changes is on: this change is marked as one by " + author + " and waits for a person to accept or reject it. Tell the person."
}

// waiting is what a document holds that nobody has decided yet.
type waiting struct {
	revisions []any
	// held says of each paragraph whether a change by the author waits in it.
	held []bool
}

func waitingIn(document []byte, author string) (waiting, error) {
	v, err := semantic(document)
	doc, ok := v.(map[string]any)
	if err != nil || !ok {
		return waiting{}, lostFidelity("document unreadable")
	}
	var w waiting
	w.revisions, _ = doc["revisions"].([]any)
	for _, p := range paragraphsOf(doc) {
		held := false
		runs, _ := p["runs"].([]any)
		for _, r := range runs {
			props := object(object(r)["props"])
			for _, name := range []string{"ins", "del"} {
				number, _ := props[name].(json.Number)
				if i, err := strconv.Atoi(number.String()); err == nil && i >= 0 && i < len(w.revisions) && object(w.revisions[i])["author"] == author {
					held = true
				}
			}
		}
		w.held = append(w.held, held)
	}
	return w, nil
}

// decided is a document after every change author has marked in it since
// earlier was accepted or rejected. Other marks stay, each with its whole entry
// in place of its number.
//
// The engine gives the marks one author makes in the same second one entry,
// also in different paragraphs. So in a paragraph where a change by the author
// waited, only a mark with a new entry is a new one; in any other all are.
func decided(document []byte, earlier waiting, author string, accept bool) (map[string]any, error) {
	v, err := semantic(document)
	doc, ok := v.(map[string]any)
	if err != nil || !ok {
		return nil, lostFidelity("document unreadable")
	}
	list, _ := doc["revisions"].([]any)
	own, before := make([]bool, len(list)), make([]bool, len(list))
	left := []any{}
	was := earlier.revisions
	for i, r := range list {
		entry, _ := r.(map[string]any)
		own[i] = entry["author"] == author && (entry["kind"] == "insert" || entry["kind"] == "delete")
		if len(was) > 0 && reflect.DeepEqual(was[0], r) {
			was, before[i] = was[1:], true
		}
		if before[i] || !own[i] {
			left = append(left, r)
		}
	}
	paragraphs := paragraphsOf(doc)
	if len(paragraphs) != len(earlier.held) {
		return nil, lostFidelity("the number of paragraphs changed")
	}
	held := map[uintptr]bool{}
	for i, p := range paragraphs {
		held[reflect.ValueOf(p).Pointer()] = earlier.held[i]
	}
	delete(doc, "revisions")
	failed := false
	// mark reads one mark of a run: whether it has it, and whether it is author's.
	mark := func(p, props map[string]any, name string) (has, mine bool) {
		n, has := props[name]
		if !has || n == nil {
			return false, false
		}
		number, _ := n.(json.Number)
		i, err := strconv.Atoi(number.String())
		if err != nil || i < 0 || i >= len(list) {
			failed = true
			return true, false
		}
		if own[i] && !(before[i] && held[reflect.ValueOf(p).Pointer()]) {
			// A person's Accept and Reject go by the kind of the entry.
			if object(list[i])["kind"] != map[string]string{"ins": "insert", "del": "delete"}[name] {
				failed = true
			}
			delete(props, name)
			return true, true
		}
		// With its whole entry, so that one this edit gave another entry or kind
		// differs from the document there was; one that was wrong before does not.
		props[name] = list[i]
		return true, false
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case []any:
			for _, v := range t {
				walk(v)
			}
		case map[string]any:
			for _, v := range t {
				walk(v)
			}
			text, isText := t["text"].(string)
			if !isText {
				return
			}
			runs, _ := t["runs"].([]any)
			if len(runs) == 0 {
				return
			}
			var b strings.Builder
			var kept []any
			off := 0
			for _, r := range runs {
				run, _ := r.(map[string]any)
				number, _ := run["len"].(json.Number)
				n, err := strconv.Atoi(number.String())
				if err != nil || n < 0 || n > len(text)-off {
					failed = true
					return
				}
				part := text[off : off+n]
				off += n
				props, _ := run["props"].(map[string]any)
				_, inserted := mark(t, props, "ins")
				_, deleted := mark(t, props, "del")
				if inserted && !accept || deleted && accept || n == 0 {
					continue
				}
				b.WriteString(part)
				run["len"] = n
				if len(props) == 0 {
					delete(run, "props")
				}
				if len(kept) > 0 {
					// The engine may split a run or join two that look the same.
					last := kept[len(kept)-1].(map[string]any)
					sum := last["len"].(int) + n
					last["len"], run["len"] = 0, 0
					same := reflect.DeepEqual(last, run)
					last["len"], run["len"] = sum-n, n
					if same {
						last["len"] = sum
						continue
					}
				}
				kept = append(kept, run)
			}
			if off != len(text) {
				failed = true
			}
			for _, r := range kept {
				run := r.(map[string]any)
				run["len"] = json.Number(strconv.Itoa(run["len"].(int)))
			}
			t["text"] = b.String()
			if t["runs"] = kept; len(kept) == 0 {
				delete(t, "runs")
			}
		}
	}
	walk(doc["body"])
	walk(doc["parts"])
	if failed {
		return nil, lostFidelity("a tracked change can't be read")
	}
	doc["revisions"] = left
	delete(doc, "core")
	return doc, nil
}

// paragraphsOf lists every paragraph of a decided document, always in the same order.
func paragraphsOf(doc map[string]any) []map[string]any {
	var out []map[string]any
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case []any:
			for _, v := range t {
				walk(v)
			}
		case map[string]any:
			if _, ok := t["text"].(string); ok {
				out = append(out, t)
			}
			for _, k := range slices.Sorted(maps.Keys(t)) {
				walk(t[k])
			}
		}
	}
	walk(doc["body"])
	walk(doc["parts"])
	return out
}

// looksOf are the looks of a paragraph's runs, in order.
func looksOf(p map[string]any) []any {
	runs, _ := p["runs"].([]any)
	out := []any{}
	for _, r := range runs {
		run, _ := r.(map[string]any)
		props, _ := run["props"].(map[string]any)
		if props == nil {
			props = map[string]any{}
		}
		if len(out) == 0 || !reflect.DeepEqual(out[len(out)-1], any(props)) {
			out = append(out, props)
		}
	}
	return out
}

// unmarked are looks without the marks of tracked changes.
func unmarked(looks []any) []any {
	out := make([]any, len(looks))
	for i, look := range looks {
		props := object(look)
		delete(props, "ins")
		delete(props, "del")
		out[i] = props
	}
	return out
}

// verifyTracked is verify for an edit saved as a tracked change by author.
func verifyTracked(tool string, params json.RawMessage, author string, base, candidate []byte) error {
	m, err := parseModel(base)
	if err != nil {
		return lostFidelity("base unreadable")
	}
	plan, err := tools[tool].plan(m, params)
	if err != nil {
		return err
	}
	earlier, err := waitingIn(base, author)
	if err != nil {
		return err
	}
	before, err := decided(base, earlier, author, false)
	if err != nil {
		return err
	}
	rejected, err := decided(candidate, earlier, author, false)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(before, rejected) {
		now := paragraphsOf(rejected)
		for i, p := range paragraphsOf(before) {
			if earlier.held[i] && !reflect.DeepEqual(p, now[i]) {
				return undecidedRefusal()
			}
		}
		return lostFidelity("rejecting the tracked change would not give back the document as it was")
	}
	accepted, err := decided(candidate, earlier, author, true)
	if err != nil {
		return err
	}
	old, now := paragraphsOf(before), paragraphsOf(accepted)
	if len(old) != len(now) {
		return lostFidelity("the number of paragraphs changed")
	}
	target := -1
	if plan.rewrite != nil {
		// The paragraphs of the body come first; those before it may hold others.
		body, _ := before["body"].([]any)
		for i, p := range old {
			if plan.rewrite.block < len(body) && reflect.ValueOf(p).Pointer() == reflect.ValueOf(body[plan.rewrite.block]).Pointer() {
				target = i
			}
		}
		if target < 0 {
			return lostFidelity("the paragraph is not there")
		}
	}
	for i := range old {
		want := old[i]["text"].(string)
		looks, new := looksOf(old[i]), looksOf(now[i])
		switch {
		case i == target:
			want = plan.rewrite.text
			if !reflect.DeepEqual(looks, new) {
				return lostFidelity("rewriting changed a run's formatting")
			}
		case target < 0:
			live := liveText(want, old[i]["runs"])
			for _, r := range plan.replacements {
				found := r.finder.in(live)
				var b strings.Builder
				last := 0
				for _, f := range found {
					b.WriteString(live[last:f[0]] + r.with)
					last = f[1]
				}
				live = b.String() + live[last:]
			}
			// What others deleted is still there, marked, and is in neither text.
			want = strings.ReplaceAll(live, string(deletedText), "")
			// Whose text it stands in is no part of a look.
			looks, new = unmarked(looks), unmarked(new)
			for _, look := range new {
				if !slices.ContainsFunc(looks, func(l any) bool { return reflect.DeepEqual(l, look) }) {
					return lostFidelity("a replaced text has another look")
				}
			}
		}
		got := now[i]["text"].(string)
		if target < 0 {
			got = strings.ReplaceAll(liveText(got, now[i]["runs"]), string(deletedText), "")
		}
		if got != want {
			return lostFidelity("accepting the tracked change would not give the text asked for")
		}
	}
	return nil
}

// undecidedRefusal is the answer to an edit of a text that holds a change by
// the same name nobody has decided yet: the engine joins the two, and the
// earlier one would be gone.
func undecidedRefusal() error {
	r := craftagent.Refuse(craftagent.ReasonNotSavable, map[string]string{"problem": "undecided_change"})
	r.Message = "This edit would overwrite an earlier tracked change in your name that nobody has accepted or rejected yet. Nothing was changed."
	r.Hint = "Tell the person what you wanted to change, and ask them to accept or reject the earlier change on the Review tab, save, and ask you again. You can still edit other text. Do not make a copy."
	r.Retry = craftagent.RetryAskPerson
	return r
}

// authorOf is who the agent's tracked changes are by.
func authorOf(name string) string {
	name = strings.Join(strings.FieldsFunc(name, func(r rune) bool { return r < 0x21 || r == 0x7f }), " ")
	if name = strings.TrimLeft(cut(name, 60), "-"); name == "" {
		name = "Crewship"
	}
	return name + " (agent)"
}
