package wordcraft

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// With Track Changes on the engine records a change of the text as a tracked
// one, which verify refused as a loss: that told the person nothing they could
// act on. A real loss, and a refusal without Track Changes, keep their reason.
func TestARefusedTrackedChangeSaysSo(t *testing.T) {
	document := func(on bool, revisions []any, change func(map[string]any)) []byte {
		d := base()
		d["settings"] = map[string]any{"trackChanges": on}
		d["revisions"] = revisions
		if change != nil {
			change(d)
		}
		return raw(t, d)
	}
	one := map[string]any{"kind": "insert", "author": "WordCraft User"}
	other := map[string]any{"kind": "delete", "author": "Jana"}
	recorded := []any{one}
	set := func(key string, v any) func(map[string]any) {
		return func(d map[string]any) { d[key] = v }
	}
	lose := set("comments", []any{"another"})
	header := func(text, style string) func(map[string]any) {
		p := para(text)
		p["props"] = map[string]any{"style": style}
		return set("parts", map[string]any{"header1": map[string]any{"blocks": []any{p}}})
	}
	const lost = "the engine changed "
	params := map[string]string{"replace_text": `{"find":"zz","replace":"y"}`, "rewrite_paragraph": `{"paragraph":0,"text":"New."}`}
	for name, c := range map[string]struct {
		tool         string
		base, result []byte
		problem      string // the start of it
	}{
		"a tracked change":                 {"insert_paragraph", document(true, nil, nil), document(true, recorded, nil), "track_changes"},
		"one more tracked change":          {"insert_paragraph", document(true, []any{other}, nil), document(true, []any{other, one}, nil), "track_changes"},
		"a loss, nothing recorded":         {"insert_paragraph", document(true, nil, nil), document(true, nil, lose), lost + "comments"},
		"a record, Track Changes off":      {"insert_paragraph", document(false, nil, nil), document(false, recorded, nil), lost + "revisions"},
		"a loss next to the record":        {"insert_paragraph", document(true, nil, nil), document(true, recorded, lose), lost},
		"a comment lost next to it":        {"insert_paragraph", document(true, nil, lose), document(true, recorded, nil), lost},
		"an earlier record lost":           {"insert_paragraph", document(true, []any{other}, nil), document(true, nil, nil), lost + "revisions"},
		"an earlier record replaced":       {"insert_paragraph", document(true, []any{other}, nil), document(true, recorded, nil), lost + "revisions"},
		"an earlier record replaced by 2":  {"insert_paragraph", document(true, []any{other}, nil), document(true, []any{one, one}, nil), lost + "revisions"},
		"a picture lost next to it":        {"insert_blocks", document(true, nil, nil), document(true, recorded, set("media", map[string]any{})), ""},
		"a picture added":                  {"insert_blocks", document(true, nil, nil), document(true, recorded, set("media", map[string]any{"image1.png": "iVBORw0KGgo=", "image2.png": "AA=="})), "track_changes"},
		"a style lost next to it":          {"insert_blocks", document(true, nil, nil), document(true, recorded, set("styles", map[string]any{"styles": []any{map[string]any{"id": "Normal"}}})), ""},
		"the text of a header":             {"replace_text", document(true, nil, header("a", "Header")), document(true, recorded, header("b", "Header")), "track_changes"},
		"the look of a header next to it":  {"replace_text", document(true, nil, header("a", "Header")), document(true, recorded, header("b", "Normal")), ""},
		"a header changed by another tool": {"rewrite_paragraph", document(true, nil, header("a", "Header")), document(true, recorded, header("b", "Header")), "rejecting the tracked change"},
	} {
		// The first difference verify meets is any of them.
		for range 20 {
			err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: c.tool}, craftagent.Call{Params: json.RawMessage(params[c.tool])}, c.base, c.result)
			if err == nil {
				t.Errorf("%s: accepted", name)
				break
			}
			r := craftagent.AsRefusal(err)
			tracked := c.problem == "track_changes"
			detail, _ := r.Detail.(map[string]string)
			if (detail["problem"] == "track_changes") != tracked || !strings.HasPrefix(detail["problem"], c.problem) || (r.Retry == craftagent.RetryAskPerson && strings.Contains(r.Message, "Track Changes is on")) != tracked {
				t.Errorf("%s: %+v", name, r)
				break
			}
		}
	}
}

func TestReadSaysTrackChangesIsOn(t *testing.T) {
	inspected := []byte(`{"blocks":[],"pages":1}`)
	on, err := readResult(inspected, readParams{Limit: 10}, nil, nil, nil, true)
	if err != nil || !strings.Contains(string(on), `"track_changes":"on`) {
		t.Errorf("%s %v", on, err)
	}
	if off, _ := readResult(inspected, readParams{Limit: 10}, nil, nil, nil, false); strings.Contains(string(off), "track_changes") {
		t.Errorf("%s", off)
	}
}

// What the engine writes for an edit with Track Changes on, and the ways such a
// result could be something else than the edit asked for.
func TestATrackedEditIsProved(t *testing.T) {
	const author = "Riley (agent)"
	by := func(kind, author string) map[string]any {
		return map[string]any{"kind": kind, "author": author, "date": "2026-12-26T02:51:48Z"}
	}
	run := func(n int, props string) string {
		if props == "" {
			return `{"len":` + strconv.Itoa(n) + `}`
		}
		return `{"len":` + strconv.Itoa(n) + `,"props":{` + props + `}}`
	}
	document := func(revisions []any, text string, runs ...string) []byte {
		d := base()
		d["settings"] = map[string]any{"trackChanges": true}
		d["revisions"] = revisions
		d["body"] = []any{para("Before", "runs", `[{"len":6}]`), para(text, "runs", "["+strings.Join(runs, ",")+"]")}
		return raw(t, d)
	}
	first := func(document []byte, text string, runs ...string) []byte {
		var d map[string]any
		if err := json.Unmarshal(document, &d); err != nil {
			t.Fatal(err)
		}
		d["body"].([]any)[0] = para(text, "runs", "["+strings.Join(runs, ",")+"]")
		return raw(t, d)
	}
	mine := []any{by("delete", author), by("insert", author)}
	jana := []any{by("delete", "Jana"), by("insert", "Jana")}
	moved := by("insert", "Jana") // as the engine reads a moved text
	moved["move_name"] = "m1"
	plain := document([]any{}, "Pay in 14 days.", run(15, ""))
	bold := document([]any{}, "Pay in 14 days.", run(7, ""), run(2, `"bold":true`), run(6, ""))
	const replace, rewrite = `{"find":"14","replace":"30"}`, `{"paragraph":1,"text":"Pay now."}`
	const back, there = "rejecting", "accepting"
	for name, c := range map[string]struct {
		tool, params string
		base, result []byte
		problem      string // "" for one that is saved
	}{
		"a replaced text":         {"replace_text", replace, plain, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")), ""},
		"in bold":                 {"replace_text", replace, bold, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"bold":true,"ins":1`), run(2, `"bold":true,"del":0`), run(6, "")), ""},
		"a deleted text":          {"replace_text", `{"find":"14 ","replace":""}`, plain, document(mine[:1], "Pay in 14 days.", run(7, ""), run(3, `"del":0`), run(5, "")), ""},
		"a rewritten paragraph":   {"rewrite_paragraph", rewrite, plain, document(mine, "Pay now.Pay in 14 days.", run(8, `"ins":1`), run(15, `"del":0`)), ""},
		"beside another's change": {"replace_text", replace, document(jana, "Pay on in 14 days.", run(4, ""), run(3, `"del":0`), run(11, "")), document(append(slices.Clone(jana), mine...), "Pay on in 3014 days.", run(4, ""), run(3, `"del":0`), run(3, ""), run(2, `"ins":3`), run(2, `"del":2`), run(6, "")), ""},
		"its own text again": {"replace_text", `{"find":"30","replace":"60"}`, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")),
			document(mine, "Pay in 6014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")), "undecided_change"},
		"its own text again, marked": {"replace_text", `{"find":"30","replace":"60"}`, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")),
			document(append(slices.Clone(mine), mine...), "Pay in 603014 days.", run(7, ""), run(2, `"ins":3`), run(2, `"ins":1,"del":2`), run(2, `"del":0`), run(6, "")), ""},
		"its own text again, the old mark moved": {"replace_text", `{"find":"30","replace":"60"}`, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")),
			document(append(slices.Clone(mine), mine...), "Pay in 6014 days.", run(7, ""), run(2, `"ins":3`), run(2, `"del":0`), run(6, "")), "undecided_change"},
		"inside another's new text": {"replace_text", `{"find":"30","replace":"60"}`, document(jana, "3014", run(2, `"ins":1`), run(2, `"del":0`)),
			document(append(slices.Clone(jana), mine...), "603014", run(2, `"ins":3`), run(2, `"ins":1,"del":2`), run(2, `"del":0`)), ""},
		"in another paragraph, one entry for both": {"rewrite_paragraph", `{"paragraph":0,"text":"After"}`, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")),
			first(document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")), "AfterBefore", run(5, `"ins":1`), run(6, `"del":0`)), ""},
		"in another paragraph, the waiting one lost": {"rewrite_paragraph", `{"paragraph":0,"text":"After"}`, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")),
			first(document(mine, "Pay in 30 days.", run(15, "")), "AfterBefore", run(5, `"ins":1`), run(6, `"del":0`)), "undecided_change"},
		"beside its own change": {"replace_text", `{"find":"days","replace":"weeks"}`, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")),
			document(append(slices.Clone(mine), mine...), "Pay in 3014 weeksdays.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(1, ""), run(5, `"ins":3`), run(4, `"del":2`), run(1, "")), ""},

		"not marked":               {"replace_text", replace, plain, document([]any{}, "Pay in 30 days.", run(15, "")), back},
		"the old text is gone":     {"replace_text", replace, plain, document(mine, "Pay in 30 days.", run(7, ""), run(2, `"ins":1`), run(6, "")), back},
		"by somebody else":         {"replace_text", replace, plain, document(jana, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")), back},
		"another text":             {"replace_text", replace, plain, document(mine, "Pay in 3114 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")), there},
		"more is deleted":          {"replace_text", replace, plain, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(3, `"del":0`), run(5, "")), there},
		"another look":             {"replace_text", replace, plain, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"bold":true,"ins":1`), run(2, `"del":0`), run(6, "")), "another look"},
		"the old text looks other": {"replace_text", replace, plain, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"bold":true,"del":0`), run(6, "")), back},
		"another's change decided": {"replace_text", replace, document(jana, "Pay on in 14 days.", run(4, ""), run(3, `"del":0`), run(11, "")), document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":1`), run(2, `"del":0`), run(6, "")), back},
		"the kinds changed round":  {"replace_text", replace, plain, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":0`), run(2, `"del":1`), run(6, "")), "can't be read"},
		"one deletion for both":    {"replace_text", replace, plain, document(mine[:1], "Pay in 3014 days.", run(7, ""), run(2, `"ins":0`), run(2, `"del":0`), run(6, "")), "can't be read"},
		"one insertion for both":   {"replace_text", replace, plain, document(mine[1:], "Pay in 3014 days.", run(7, ""), run(2, `"ins":0`), run(2, `"del":0`), run(6, "")), "can't be read"},
		// Marks changed round before the edit are not its doing: the document can
		// still be edited. Those it changes round itself are refused, whoever's.
		"another's kinds changed round before": {"replace_text", replace, document(jana, "Pay on in 14 days.", run(4, ""), run(3, `"ins":0`), run(11, "")), document(append(slices.Clone(jana), mine...), "Pay on in 3014 days.", run(4, ""), run(3, `"ins":0`), run(3, ""), run(2, `"ins":3`), run(2, `"del":2`), run(6, "")), ""},
		"its own kinds changed round before": {"rewrite_paragraph", `{"paragraph":0,"text":"After"}`, document(mine, "Pay on in 14 days.", run(4, ""), run(3, `"ins":0`), run(11, "")),
			first(document(append(slices.Clone(mine), mine...), "Pay on in 14 days.", run(4, ""), run(3, `"ins":0`), run(11, "")), "AfterBefore", run(5, `"ins":3`), run(6, `"del":2`)), ""},
		"another's insertion now names a deletion":          {"replace_text", replace, document(jana, "Pay on in 14 days.", run(4, ""), run(3, `"ins":1`), run(11, "")), document(append(slices.Clone(jana), mine...), "Pay on in 3014 days.", run(4, ""), run(3, `"ins":0`), run(3, ""), run(2, `"ins":3`), run(2, `"del":2`), run(6, "")), back},
		"another's insertion now marked deleted":            {"replace_text", replace, document(jana, "Pay on in 14 days.", run(4, ""), run(3, `"ins":1`), run(11, "")), document(append(slices.Clone(jana), mine...), "Pay on in 3014 days.", run(4, ""), run(3, `"del":1`), run(3, ""), run(2, `"ins":3`), run(2, `"del":2`), run(6, "")), back},
		"another's entry now of the other kind":             {"replace_text", replace, document(jana[:1], "Pay on in 14 days.", run(4, ""), run(3, `"del":0`), run(11, "")), document([]any{jana[1], mine[0], mine[1]}, "Pay on in 3014 days.", run(4, ""), run(3, `"del":0`), run(3, ""), run(2, `"ins":2`), run(2, `"del":1`), run(6, "")), back},
		"the new text also marked another's, changed round": {"replace_text", replace, document(jana, "Pay on in 14 days.", run(4, ""), run(3, `"ins":1`), run(11, "")), document(append(slices.Clone(jana), mine...), "Pay on in 3014 days.", run(4, ""), run(3, `"ins":1`), run(3, ""), run(2, `"ins":3,"del":1`), run(2, `"del":2`), run(6, "")), there},
		"another's moved text":                              {"replace_text", replace, document([]any{moved}, "Pay on in 14 days.", run(4, ""), run(3, `"ins":0`), run(11, "")), document([]any{moved, mine[0], mine[1]}, "Pay on in 3014 days.", run(4, ""), run(3, `"ins":0`), run(3, ""), run(2, `"ins":2`), run(2, `"del":1`), run(6, "")), ""},
		"a mark that names none":                            {"replace_text", replace, plain, document(mine, "Pay in 3014 days.", run(7, ""), run(2, `"ins":7`), run(2, `"del":0`), run(6, "")), "can't be read"},
		"another rewritten text":                            {"rewrite_paragraph", rewrite, plain, document(mine, "Pay new.Pay in 14 days.", run(8, `"ins":1`), run(15, `"del":0`)), there},
	} {
		err := verifyTracked(c.tool, json.RawMessage(c.params), author, c.base, c.result)
		if c.problem == "" {
			if err != nil {
				t.Errorf("%s: %+v", name, craftagent.AsRefusal(err))
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if detail, _ := craftagent.AsRefusal(err).Detail.(map[string]string); !strings.Contains(detail["problem"], c.problem) {
			t.Errorf("%s: %v, want %s", name, detail, c.problem)
		}
	}
}

func TestWhoATrackedChangeIsBy(t *testing.T) {
	for name, want := range map[string]string{"Riley": "Riley (agent)", " Jana \n Nová ": "Jana Nová (agent)", "--save": "save (agent)", "": "Crewship (agent)"} {
		if got := authorOf(name); got != want {
			t.Errorf("%q: %q", name, got)
		}
	}
}
