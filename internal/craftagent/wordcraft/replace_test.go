package wordcraft

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// Filling in a template took one call and one version for each field, and a
// text that was not there came back as "unchanged" without a word.
func TestSeveralTextsAreReplacedInOneCall(t *testing.T) {
	d := doc(para("Contract [NO]"), table([]string{"Price", "[PRICE]"}))
	d["parts"] = map[string]any{"header1": map[string]any{"blocks": []any{para("[FIRM]")}}}
	m, err := parseModel(raw(t, d))
	if err != nil {
		t.Fatal(err)
	}
	for params, want := range map[string]struct {
		reason   string
		commands int
		warning  string
	}{
		`{"find":"[NO]","replace":"7"}`:                   {"", 1, ""},
		`{"find":"[no]","replace":"7"}`:                   {"", 1, ""},
		`{"find":"[no]","replace":"7","match_case":true}`: {"", 1, `"[no]"`},
		`{"replacements":[{"find":"[NO]","replace":"7"},{"find":"[PRICE]","replace":"50"},{"find":"[FIRM]","replace":""}]}`:    {"", 3, ""},
		`{"replacements":[{"find":"[NO]","replace":"7"},{"find":"[DATE]","replace":"1. 1."}]}`:                                 {"", 2, `"[DATE]"`},
		`{"find":"x","replacements":[{"find":"[NO]","replace":"7"}]}`:                                                          {craftagent.ReasonInvalid, 0, ""},
		`{"replacements":[{"find":"","replace":"7"}]}`:                                                                         {craftagent.ReasonInvalid, 0, ""},
		`{"replacements":[{"find":"[NO]","replace":"[PRICE] 7"},{"find":"[price]","replace":"50"}]}`:                           {craftagent.ReasonInvalid, 0, ""},
		`{"replacements":[` + strings.TrimSuffix(strings.Repeat(`{"find":"a","replace":"b"},`, maxReplacements+1), ",") + `]}`: {craftagent.ReasonInvalid, 0, ""},
		`{}`: {craftagent.ReasonInvalid, 0, ""},
	} {
		p, err := planReplace(m, json.RawMessage(params))
		if reason(err) != want.reason || len(p.commands) != want.commands || (want.warning == "") != (len(p.warnings) == 0) || !strings.Contains(fmt.Sprint(p.warnings), want.warning) {
			t.Errorf("%.100s: %d commands %q %v", params, len(p.commands), p.warnings, err)
		}
	}
}

// The engine replaces the pairs one after another, the caller looked for them
// all in the text as it was. A call where the two differ was saved with a text
// nobody asked for ("Ax", A to B and Bx to C, became C).
func TestReplacementsThatWouldMeetAreRefused(t *testing.T) {
	deleted := para("a old b")
	deleted["runs"] = []any{map[string]any{"len": 2}, map[string]any{"len": 3, "props": map[string]any{"del": 1}}, map[string]any{"len": 2}}
	pairs := func(p ...string) string {
		var list []any
		for i := 0; i < len(p); i += 2 {
			list = append(list, map[string]string{"find": p[i], "replace": p[i+1]})
		}
		b, _ := json.Marshal(list)
		return `"replacements":` + string(b)
	}
	const word = `"whole_word":true,`
	for name, c := range map[string]struct {
		text    any
		params  string
		problem string // "" when the call goes through
	}{
		"across the edge of a replacement":   {"Ax", pairs("A", "B", "Bx", "C"), "appear"},
		"seen between two steps only":        {"Ax", pairs("A", "B", "Bx", "C", "x", "D"), "appear"},
		"in the replacement itself":          {"Ax y", pairs("A", "y1", "y", "z"), "appear"},
		"of an earlier pair":                 {"A y", pairs("A", "B", "y", "A"), "appear"},
		"joined by a deletion":               {"a-b", pairs("-", "", "ab", "c"), "changes where"},
		"overlap":                            {"abc", pairs("ab", "X", "bc", "Y"), "overlap"},
		"one inside the other":               {"Jan Novak", pairs("Jan Novak", "X", "Novak", "Y"), "overlap"},
		"the same text twice":                {"abc", pairs("ab", "X", "ab", "Y"), "twice"},
		"the same text in capitals":          {"abc", pairs("ab", "X", "AB", "Y"), "twice"},
		"other case, letters matched":        {"ab AB", `"match_case":true,` + pairs("ab", "X", "AB", "Y"), ""},
		"case of a created text":             {"Ax", `"match_case":true,` + pairs("A", "b", "Bx", "C"), ""},
		"whole word: only part of a word":    {"cat dog", word + pairs("cat", "dogma", "dog", "cow"), ""},
		"whole word: a word is created":      {"cat dog", word + pairs("cat", "my dog", "dog", "cow"), "appear"},
		"whole word: overlap in a word only": {"abc ab", word + pairs("abc", "X", "ab", "Y"), ""},
		"whole word: Czech letters":          {"řád řádek", word + pairs("řád", "zákon", "ádek", "X"), ""},
		"whole word: a neighbour joins it":   {"-a", word + pairs("a", "b", "-", "c"), ""},
		"texts apart":                        {"Ax bc", pairs("A", "B", "bc", "Y"), ""},
		"its own text again":                 {"Price Kc", pairs("Kc", "Kc net", "Price", "Total"), ""},
		"across a tracked deletion":          {deleted, pairs("a ", "x", " b", "y", "a  b", "z"), ""},
	} {
		p, ok := c.text.(map[string]any)
		if !ok {
			p = para(c.text.(string))
		}
		m, err := parseModel(raw(t, doc(p)))
		if err != nil {
			t.Fatal(err)
		}
		_, err = planReplace(m, json.RawMessage("{"+c.params+"}"))
		got := ""
		if err != nil {
			got = fmt.Sprint(craftagent.AsRefusal(err).Detail)
		}
		if (err != nil) != (c.problem != "") || !strings.Contains(got, c.problem) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// Without replace the text was deleted.
func TestOnlyAnEmptyReplaceDeletes(t *testing.T) {
	m, err := parseModel(raw(t, doc(para("Contract [NO]"))))
	if err != nil {
		t.Fatal(err)
	}
	for params, want := range map[string]string{
		`{"replacements":[{"find":"[NO]"}]}`:                craftagent.ReasonInvalid,
		`{"replacements":[{"find":"[NO]","replace":null}]}`: craftagent.ReasonInvalid,
		`{"find":"[NO]"}`:                                 craftagent.ReasonInvalid,
		`{"find":"[NO]","replace":null}`:                  craftagent.ReasonInvalid,
		`{"replacements":[{"find":"[NO]","replace":""}]}`: "",
		`{"find":"[NO]","replace":""}`:                    "",
	} {
		if _, err := planReplace(m, json.RawMessage(params)); reason(err) != want {
			t.Errorf("%s: %v", params, err)
		}
	}
}

// The host traces the pairs on the text, so it has to stop before it writes
// out one that they blow up.
func TestReplacementsThatBlowUpAParagraphAreRefused(t *testing.T) {
	pairs := func(p ...string) (out []replacement) {
		for i := 0; i < len(p); i += 2 {
			out = append(out, replacement{p[i], p[i+1], newFinder(p[i], false, false)})
		}
		return out
	}
	for name, c := range map[string]struct {
		text   string
		pairs  []replacement
		reason string
	}{
		"at the limit":              {"a b", pairs("a", strings.Repeat("x", 9), "b", strings.Repeat("y", 10)), ""},
		"a byte over":               {"a b", pairs("a", strings.Repeat("x", 10), "b", strings.Repeat("y", 10)), craftagent.ReasonTooLarge},
		"over in the first step":    {"aaa", pairs("a", strings.Repeat("x", 10), "b", "y"), craftagent.ReasonTooLarge},
		"over on the way only":      {"a bbbbbbbbbb", pairs("a", strings.Repeat("x", 15), "b", ""), craftagent.ReasonTooLarge},
		"long, nothing to replace":  {strings.Repeat("c", 30), pairs("a", "x", "b", "y"), ""},
		"long before any is":        {strings.Repeat("c", 30) + "a", pairs("a", "", "b", "y"), craftagent.ReasonTooLarge},
		"each letter of the result": {"a", pairs("a", strings.Repeat("b", 10), "b", strings.Repeat("c", 10)), craftagent.ReasonInvalid},
	} {
		err := conflict(c.text, c.pairs, 20)
		if reason(err) != c.reason {
			t.Errorf("%s: %+v", name, err)
		}
		if c.reason == craftagent.ReasonTooLarge && !strings.Contains(craftagent.AsRefusal(err).Hint, "Split") {
			t.Errorf("%s: hint %q", name, craftagent.AsRefusal(err).Hint)
		}
	}
	// The limit holds in the tool too.
	m, err := parseModel(raw(t, doc(para(strings.Repeat("a", 2000)+" b"))))
	if err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]any{"replacements": []any{map[string]string{"find": "a", "replace": strings.Repeat("x", 1000)}, map[string]string{"find": "b", "replace": "y"}}})
	if _, err := planReplace(m, params); reason(err) != craftagent.ReasonTooLarge {
		t.Errorf("2 MB from one paragraph: %v", err)
	}
}
