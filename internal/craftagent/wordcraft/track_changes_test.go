package wordcraft

import (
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
	for name, c := range map[string]struct {
		tool         string
		base, result []byte
		problem      string // the start of it
	}{
		"a tracked change":                 {"replace_text", document(true, nil, nil), document(true, recorded, nil), "track_changes"},
		"one more tracked change":          {"replace_text", document(true, []any{other}, nil), document(true, []any{other, one}, nil), "track_changes"},
		"a loss, nothing recorded":         {"replace_text", document(true, nil, nil), document(true, nil, lose), lost + "comments"},
		"a record, Track Changes off":      {"replace_text", document(false, nil, nil), document(false, recorded, nil), lost + "revisions"},
		"a loss next to the record":        {"replace_text", document(true, nil, nil), document(true, recorded, lose), lost},
		"a comment lost next to it":        {"replace_text", document(true, nil, lose), document(true, recorded, nil), lost},
		"an earlier record lost":           {"replace_text", document(true, []any{other}, nil), document(true, nil, nil), lost + "revisions"},
		"an earlier record replaced":       {"replace_text", document(true, []any{other}, nil), document(true, recorded, nil), lost + "revisions"},
		"an earlier record replaced by 2":  {"replace_text", document(true, []any{other}, nil), document(true, []any{one, one}, nil), lost + "revisions"},
		"a picture lost next to it":        {"insert_blocks", document(true, nil, nil), document(true, recorded, set("media", map[string]any{})), ""},
		"a picture added":                  {"insert_blocks", document(true, nil, nil), document(true, recorded, set("media", map[string]any{"image1.png": "iVBORw0KGgo=", "image2.png": "AA=="})), "track_changes"},
		"a style lost next to it":          {"insert_blocks", document(true, nil, nil), document(true, recorded, set("styles", map[string]any{"styles": []any{map[string]any{"id": "Normal"}}})), ""},
		"the text of a header":             {"replace_text", document(true, nil, header("a", "Header")), document(true, recorded, header("b", "Header")), "track_changes"},
		"the look of a header next to it":  {"replace_text", document(true, nil, header("a", "Header")), document(true, recorded, header("b", "Normal")), ""},
		"a header changed by another tool": {"rewrite_paragraph", document(true, nil, header("a", "Header")), document(true, recorded, header("b", "Header")), lost},
	} {
		// The first difference verify meets is any of them.
		for range 20 {
			err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: c.tool}, craftagent.Call{}, c.base, c.result)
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
