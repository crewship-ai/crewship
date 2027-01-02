package cadcraft

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// The fixtures are the pinned engine's own output (cadcraft 0.21.0+8c0f7658,
// cadcraft-cli run … --save): apartment-foreign.dxf is the handover sample
// apartment.dxf with another application's xdata (ACME_FM on door line 117),
// an entity type CADCraft does not model (ACME_DOORTAG 11F1) and its APPID;
// stretch-door.dxf is CADCraft's save of it after STRETCH moved the bathroom
// door 200 mm. lost-*.dxf are stretch-door.dxf with one thing removed by hand.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseKeepsEntityHandlesAndForeignData(t *testing.T) {
	d, err := parseDXF(fixture(t, "apartment-foreign.dxf"))
	if err != nil {
		t.Fatal(err)
	}
	if e := d.Entities["117"]; e == nil || e.Type != "LINE" || len(e.Apps) != 1 || e.Apps[0] != "ACME_FM" {
		t.Fatalf("door line 117: %+v", e)
	}
	if e := d.Entities["11F1"]; e == nil || e.Type != "ACME_DOORTAG" {
		t.Fatalf("unknown entity 11F1: %+v", e)
	}
	if !d.Names["APPID/ACME_FM"] || !d.Names["LAYER/A-DOOR"] || !d.Header["$INSUNITS"] {
		t.Fatalf("names/header: %v %v", d.Names, d.Header)
	}
}

// The first CADCraft save of a drawing from another program renumbers table
// handles, adds header variables and regenerates dimension and table blocks;
// the check accepts that and names exactly the entities the command changed.
func TestStretchKeepsEverythingElse(t *testing.T) {
	base, cand := fixture(t, "apartment-foreign.dxf"), fixture(t, "stretch-door.dxf")
	if err := verify("stretch", json.RawMessage(`{"window":[[8950,4100],[9850,5150]],"delta":[200,0]}`), base, cand); err != nil {
		t.Fatalf("stretch refused: %v", craftagent.AsRefusal(err).Detail)
	}
	a, _ := parseDXF(base)
	b, _ := parseDXF(cand)
	f := entityDiff(a, b)
	if len(f.Added) != 0 || len(f.Removed) != 0 {
		t.Fatalf("entities added/removed: %+v", f)
	}
	for _, h := range []string{"104", "105", "117", "118"} {
		if !contains(f.Changed, h) {
			t.Fatalf("%s not changed: %v", h, f.Changed)
		}
	}
	// The unknown entity and the other program's data are untouched.
	if contains(f.Changed, "11F1") {
		t.Fatalf("unknown entity changed: %v", f.Changed)
	}
}

func TestVerifyRefusesLosses(t *testing.T) {
	base := fixture(t, "stretch-door.dxf")
	cases := map[string]struct {
		cand []byte
		want string
	}{
		"xdata":  {fixture(t, "lost-xdata.dxf"), "extended data ACME_FM of entity 117"},
		"entity": {fixture(t, "lost-entity.dxf"), "entity 11F1 (ACME_DOORTAG)"},
		"layer":  {[]byte(strings.Replace(string(base), "A-FURN", "A-FURN-X", -1)), "table record LAYER/A-FURN"},
		"header": {[]byte(strings.Replace(string(base), "$INSUNITS", "$XINSUNITS", 1)), "header variable $INSUNITS"},
	}
	for name, c := range cases {
		err := verify("move", nil, base, c.cand)
		r := craftagent.AsRefusal(err)
		if r == nil || r.Reason != craftagent.ReasonLostFidelity {
			t.Fatalf("%s: want lost_fidelity, got %v", name, err)
		}
		parts, _ := r.Detail.(map[string]any)["parts"].([]string)
		if !contains(parts, c.want) {
			t.Fatalf("%s: parts %v lack %q", name, parts, c.want)
		}
	}
}

func TestEraseMayRemoveOnlyNamedEntities(t *testing.T) {
	base := fixture(t, "stretch-door.dxf")
	cand := fixture(t, "lost-entity.dxf")
	if err := verify("erase", json.RawMessage(`{"handles":["11f1"]}`), base, cand); err != nil {
		t.Fatalf("erase of the named entity refused: %v", err)
	}
	if err := verify("erase", json.RawMessage(`{"handles":["117"]}`), base, cand); err == nil {
		t.Fatal("erase removed an entity it did not name")
	}
	if err := verify("rename", json.RawMessage(`{"table":"layer","from":"A-FURN","to":"A-FURN-X"}`), base, []byte(strings.Replace(string(base), "A-FURN", "A-FURN-X", -1))); err != nil {
		t.Fatalf("rename refused: %v", craftagent.AsRefusal(err).Detail)
	}
	if err := verify("erase", nil, base, cand); err == nil {
		t.Fatal("missing call parameters allowed removal")
	}
	wrong := []byte(strings.ReplaceAll(string(base), "A-FURN", "A-OTHER"))
	if err := verify("rename", json.RawMessage(`{"table":"layer","from":"A-FURN","to":"A-FURN-X"}`), base, wrong); err == nil {
		t.Fatal("rename accepted an unrelated destination")
	}

}

func TestCheckParamsRefusesFilesAndScripts(t *testing.T) {
	for _, raw := range []string{`{"path":"/etc/passwd"}`, `{"a":{"patternFile":"x.pat"}}`, `{"data":"AAAA"}`, `[1]`, `{"x":`} {
		if _, err := checkParams("move", json.RawMessage(raw)); err == nil {
			t.Fatalf("%s accepted", raw)
		}
	}
	for _, name := range []string{"../a.dxf", "x.DWG", "C:block", ""} {
		raw, _ := json.Marshal(map[string]any{"name": name, "at": []float64{0, 0}})
		if _, err := checkParams("insert", raw); err == nil {
			t.Fatalf("insert %q accepted", name)
		}
	}
	if p, err := checkParams("move", nil); err != nil || string(p) != "{}" {
		t.Fatalf("empty params: %s %v", p, err)
	}
}

func TestPolicyHasNoScriptOrFileCommands(t *testing.T) {
	p := craftagent.MustPolicy("cadcraft")
	if p.Handoff != craftagent.HandoffLease {
		t.Fatalf("handoff %s", p.Handoff)
	}
	for _, tl := range p.Tools {
		switch tl.EngineName() {
		case "script", "cmdline", "lisp", "appload", "open", "save", "qsave", "saveas", "export", "plot", "wblock", "xattach", "import", "render", "document.bytes", "new":
			t.Fatalf("policy offers %s", tl.Name)
		}
		if tl.Access == craftagent.AccessWrite && (len(tl.Formats) != 1 || tl.Formats[0] != "dxf") {
			t.Fatalf("%s: write formats %v", tl.Name, tl.Formats)
		}
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// The pinned engine's stretch of the bathroom door leaves the wall hatches 113 and 114 where
// they were; such a save is refused. An engine that moves them (the patch's fix) is not.
func TestStretchRefusesHatchesLeftBehind(t *testing.T) {
	a, _ := parseDXF(fixture(t, "apartment-foreign.dxf"))
	b, _ := parseDXF(fixture(t, "stretch-door.dxf"))
	window := json.RawMessage(`{"window":[[8950,4100],[9850,5150]],"delta":[200,0]}`)
	f := entityDiff(a, b)
	left := stretchedHatchesLeft("stretch", window, b, f.Changed)
	if strings.Join(left, ",") != "113,114" {
		t.Fatalf("left %v", left)
	}
	r := craftagent.AsRefusal(hatchRefusal(left))
	if r == nil || r.Reason != craftagent.ReasonLostFidelity || !strings.Contains(r.Detail.(map[string]any)["message"].(string), "nothing was saved") {
		t.Fatalf("refusal %+v", r)
	}
	if left := stretchedHatchesLeft("stretch", window, b, append(f.Changed, "113", "114")); len(left) != 0 {
		t.Fatalf("moved hatches refused: %v", left)
	}
	if left := stretchedHatchesLeft("move", window, b, f.Changed); len(left) != 0 {
		t.Fatalf("move refused: %v", left)
	}
	if left := stretchedHatchesLeft("stretch", json.RawMessage(`{"polygon":[[8950,4100],[9850,4100],[9850,5150],[8950,5150]],"delta":[200,0]}`), b, f.Changed); strings.Join(left, ",") != "113,114" {
		t.Fatalf("polygon %v", left)
	}
}

// A CADCraft save renumbers the records that are not entities and carries every pointer with
// them, another application's too: foreign-refs.dxf has ACME_FM data on door line 117 that
// holds the handles of layer A-DOOR (1165) and of entity 118, and an ACME_DOORTAG pointing to
// both; foreign-refs-saved.dxf is the pinned engine's save of it (A-DOOR is 2238 there).
func TestRenumberedHandlesStillNameTheirRecords(t *testing.T) {
	base, saved := fixture(t, "foreign-refs.dxf"), fixture(t, "foreign-refs-saved.dxf")
	if err := verify("move", nil, base, saved); err != nil {
		t.Fatalf("consistent renumbering refused: %v", craftagent.AsRefusal(err).Detail)
	}
	a, _ := parseDXF(base)
	b, _ := parseDXF(saved)
	if a.Dangling != 0 || b.Dangling != 0 {
		t.Fatalf("dangling %d %d", a.Dangling, b.Dangling)
	}
	got := renumberedForeign(a, b)
	if len(got) != 1 || got[0] != "ACME_FM data on entity 117 points to LAYER/A-DOOR, renumbered 1165 → 2238" {
		t.Fatalf("renumbered %q", got)
	}
	// A pointer moved to another layer, or to nothing, is refused.
	cases := map[string]struct{ from, to, want string }{
		"retargeted": {"1005\n2238\n", "1005\n2239\n", "reference of ACME_FM on entity 117 to LAYER/A-DOOR"},
		"dangling":   {"1005\n2238\n", "1005\nFFFFF\n", "pointers to records that are not in the file: 1 (base 0)"},
	}
	for name, c := range cases {
		text := strings.ReplaceAll(string(saved), "\r\n", "\n")
		if !strings.Contains(text, c.from) {
			t.Fatalf("%s: fixture lacks %q", name, c.from)
		}
		err := verify("move", nil, base, []byte(strings.Replace(text, c.from, c.to, 1)))
		r := craftagent.AsRefusal(err)
		if r == nil {
			t.Fatalf("%s accepted", name)
		}
		parts, _ := r.Detail.(map[string]any)["parts"].([]string)
		if !contains(parts, c.want) {
			t.Fatalf("%s: parts %v lack %q", name, parts, c.want)
		}
	}
}

func TestOnlyTargetDimensionCanReplaceItsGeneratedBlock(t *testing.T) {
	base := fixture(t, "stretch-door.dxf")
	if !strings.Contains(string(base), "*D1") {
		t.Fatal("missing dimension fixture")
	}
	updated := []byte(strings.ReplaceAll(string(base), "*D1", "*D900"))
	for _, tc := range []struct {
		tool, params string
		ok           bool
	}{
		{"dimedit", `{"handles":["132"]}`, true},
		{"dimtedit", `{"handles":["132"]}`, true},
		{"dimedit", `{"handles":["133"]}`, false},
		{"move", `{"handles":["132"]}`, true},
		{"move", `{"handles":["133"]}`, false},
		{"textedit", `{"handle":"132"}`, true},
		{"line", `{"points":[[0,0],[1,1]]}`, false},
	} {
		err := verify(tc.tool, json.RawMessage(tc.params), base, updated)
		if (err == nil) != tc.ok {
			t.Errorf("%s %s: %v", tc.tool, tc.params, err)
		}
	}
}

// dimension.dxf holds line 11DF, dimension 11E0 that measures it and is linked
// to it, and dimension 222F on its own. The engine draws a dimension anew with
// the object it measures: every move of a dimensioned wall was refused.
func TestADimensionFollowsTheObjectItMeasures(t *testing.T) {
	base := fixture(t, "dimension.dxf")
	redrawn := []byte(strings.ReplaceAll(string(base), "*D1", "*D3"))
	longer := edited(t, redrawn, "AcDbLine\n 10\n0.0\n 20\n0.0\n 30\n0.0\n 11\n1000.0", "AcDbLine\n 10\n0.0\n 20\n0.0\n 30\n0.0\n 11\n1200.0")
	both := []byte(strings.ReplaceAll(string(longer), "*D2", "*D4"))
	alone := []byte(strings.ReplaceAll(string(base), "*D2", "*D4"))
	coloured := edited(t, redrawn, "100\nAcDbLine\n 10\n0.0\n 20\n0.0\n 30\n0.0\n 11\n1000.0", " 62\n1\n100\nAcDbLine\n 10\n0.0\n 20\n0.0\n 30\n0.0\n 11\n1000.0")
	line, dim := fixture(t, "dimension-line-erased.dxf"), fixture(t, "dimension-erased.dxf")
	for name, tc := range map[string]struct {
		tool, params string
		result       []byte
		ok           bool
	}{
		"the measured line moves":           {"move", `{"handles":["11DF"]}`, longer, true},
		"the measured line by number":       {"move", `{"handle":4575}`, longer, true},
		"the measured line stays":           {"move", `{"handles":["11DF"]}`, redrawn, false},
		"the measured line changes colour":  {"properties.set", `{"handles":["11DF"]}`, coloured, false},
		"the dimension moves":               {"move", `{"handles":["11E0"]}`, redrawn, true},
		"another dimension moves":           {"move", `{"handles":["222F"]}`, longer, false},
		"one more is drawn anew":            {"move", `{"handles":["11DF"]}`, both, false},
		"a line is stretched":               {"stretch", `{"window":[[1190,-5],[1300,5]]}`, longer, true},
		"a stretch elsewhere":               {"stretch", `{"window":[[5000,5000],[6000,6000]]}`, redrawn, false},
		"a stretch of the other dimension":  {"stretch", `{"window":[[650,850],[750,950]]}`, redrawn, false},
		"a dimension without a link":        {"stretch", `{"window":[[650,850],[750,950]]}`, alone, true},
		"the same, points as text":          {"stretch", `{"window":["650,850","750,950"]}`, alone, true},
		"the same by a fence":               {"stretch", `{"fence":[[300,800],[300,1000]]}`, alone, true},
		"a fence next to it":                {"stretch", `{"fence":[[650,850],[750,950]]}`, alone, false},
		"a dimension the stretch misses":    {"stretch", `{"window":[[5000,5000],[6000,6000]]}`, alone, false},
		"a stretch that also draws another": {"stretch", `{"window":[[5000,5000],[6000,6000]]}`, both, false},
		"dimedit names the line":            {"dimedit", `{"handles":["11DF"]}`, longer, false},
		"the measured line erased":          {"erase", `{"handles":["11DF"]}`, line, true},
		"the dimension erased":              {"erase", `{"handles":["11E0"]}`, dim, true},
		"erased, another one named":         {"erase", `{"handles":["222F"]}`, dim, false},
		"a line lost by a move":             {"move", `{"handles":["11DF"]}`, line, false},
		"a dimension lost by a move":        {"move", `{"handles":["11E0"]}`, dim, false},
	} {
		if err := verify(tc.tool, json.RawMessage(tc.params), base, tc.result); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, craftagent.AsRefusal(err))
		}
	}
}

// edited is raw with one piece of it replaced.
func edited(t *testing.T, raw []byte, from, to string) []byte {
	t.Helper()
	if n := strings.Count(string(raw), from); n != 1 {
		t.Fatalf("%q is %d times in the fixture", from, n)
	}
	return []byte(strings.Replace(string(raw), from, to, 1))
}

// Erasing a dimensioned object takes the dimension's own link records with
// it. A dictionary or class of anything else lost in the same save is a loss.
func TestOnlyTheDimensionsOwnRecordsGoWithIt(t *testing.T) {
	const another = "  0\nDICTIONARY\n  5\nF001\n330\n222F\n100\nAcDbDictionary\n  3\nACME_DATA\n350\n222F\n"
	const link = "  0\nDICTIONARY\n  5\n3238\n"
	const class = "  0\nCLASS\n  1\nACME\n  2\nAcmeDoorTag\n  3\nACME\n 90\n0\n280\n0\n281\n0\n"
	const classes = "  2\nCLASSES\n"
	const objects = "  2\nOBJECTS\n"
	plain := fixture(t, "dimension.dxf")
	withDictionary := edited(t, plain, objects, objects+another)
	withClass := edited(t, plain, classes, classes+class)
	shared := edited(t, plain, "  3\nACAD_DIMASSOC\n", "  3\nACME_DATA\n350\n222F\n  3\nACAD_DIMASSOC\n")
	if !strings.Contains(string(plain), link) {
		t.Fatal("the fixture lacks the dimension's dictionary")
	}
	// The line is gone and the dimension's own records stay: nothing else may
	// go in their place.
	linked := edited(t, plain, "\n  0\nLINE\n  5\n11DF\n", "\n  0\nPOINT\n  5\nF00F\n")
	linked = []byte(strings.NewReplacer("331\n11DF\n", "331\n222F\n", "1005\n11DF\n", "1005\n222F\n").Replace(string(linked)))
	erase := json.RawMessage(`{"handles":["11DF"]}`)
	if err := verify("erase", erase, plain, linked); err != nil {
		t.Errorf("the line erased, the link kept: %v", craftagent.AsRefusal(err))
	}
	if err := verify("erase", erase, withDictionary, linked); err == nil {
		t.Error("another dictionary went in place of the dimension's own")
	}
	unlinked := edited(t, fixture(t, "dimension-line-erased.dxf"), classes, classes+strings.NewReplacer("ACME", "DIMASSOC", "AcmeDoorTag", "AcDbDimAssoc").Replace(class))
	if err := verify("erase", erase, plain, unlinked); err != nil {
		t.Errorf("the class kept: %v", craftagent.AsRefusal(err))
	}
	if err := verify("erase", erase, withClass, unlinked); err == nil {
		t.Error("another class went in place of the links' own")
	}
	for name, erased := range map[string]struct{ handle, file string }{"line": {"11DF", "dimension-line-erased.dxf"}, "dimension": {"11E0", "dimension-erased.dxf"}} {
		saved := fixture(t, erased.file)
		params := json.RawMessage(`{"handles":["` + erased.handle + `"]}`)
		for what, tc := range map[string]struct {
			base, result []byte
			want         string
		}{
			"own records":                {plain, saved, ""},
			"another dictionary kept":    {withDictionary, edited(t, saved, objects, objects+another), ""},
			"another dictionary lost":    {withDictionary, saved, "records OBJECTS/DICTIONARY"},
			"another class kept":         {withClass, edited(t, saved, classes, classes+class), ""},
			"another class lost":         {withClass, saved, "records CLASSES/CLASS"},
			"more in its own dictionary": {shared, saved, "records OBJECTS/DICTIONARY"},
		} {
			err := verify("erase", params, tc.base, tc.result)
			if tc.want == "" {
				if err != nil {
					t.Errorf("%s, %s: %v", name, what, craftagent.AsRefusal(err))
				}
				continue
			}
			if err == nil {
				t.Errorf("%s, %s: accepted", name, what)
				continue
			}
			parts, _ := craftagent.AsRefusal(err).Detail.(map[string]any)["parts"].([]string)
			if len(parts) != 1 || !strings.HasPrefix(parts[0], tc.want) {
				t.Errorf("%s, %s: %v", name, what, parts)
			}
		}
	}
}
