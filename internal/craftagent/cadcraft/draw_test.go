package cadcraft

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

func TestObjectsAreDrawnEachOnItsLayer(t *testing.T) {
	base := fixture(t, "apartment.dxf")
	got, err := drawSteps(json.RawMessage(`{"layers":[{"name":"DIMS","color":3}],"objects":[
		{"draw":"line","points":[[0,0],[1,0]],"layer":"a-wall"},{"draw":"line","points":[[1,0],[1,1]],"layer":"A-WALL"},
		{"draw":"text","at":[0,0],"text":"x"},{"draw":"pline","points":[[0,0],[1,0]],"layer":"NEW"},{"draw":"text","at":[0,0],"text":"y","layer":"DIMS"}]}`), base)
	if err != nil {
		t.Fatalf("%+v", craftagent.AsRefusal(err).Detail)
	}
	want := []string{
		`layer.new {"name":"DIMS","color":3}`,
		`layer.current {"name":"a-wall"}`, `line {"points":[[0,0],[1,0]]}`, `line {"points":[[1,0],[1,1]]}`,
		`layer.current {"name":"0"}`, `text {"at":[0,0],"text":"x"}`,
		`layer.new {"name":"NEW"}`, `layer.current {"name":"NEW"}`, `pline {"points":[[0,0],[1,0]]}`,
		`layer.current {"name":"DIMS"}`, `text {"at":[0,0],"text":"y"}`, `layer.current {"name":"0"}`,
	}
	if s := strings.ReplaceAll(strings.Join(got, "\n"), "--cmd\n", ""); s != strings.Join(want, "\n") {
		t.Errorf("got\n%s", s)
	}
	for params, hint := range map[string]string{
		`{}`:                             "1 to 200 objects",
		`{"objects":[],"other":1}`:       "send objects",
		`{"objects":[{"draw":"erase"}]}`: "draw is one of",
		`{"objects":[{"draw":"line","points":[[0,0],[1,0]]},{"draw":"line","points":[[0,0],[1,0]],"colour":1}]}`: "line, colour: this tool does not have",
		`{"objects":[{"draw":"line","points":[[0,0],[1,0]],"layer":5}]}`:                                         "name of a layer",
		`{"objects":[{"draw":"line","points":[[0,0],[0,0]]}]}`:                                                   "at least 2 different",
		`{"objects":[{"draw":"line","points":["0,0","1,1"]}]}`:                                                   "a list of [x, y] numbers",
		`{"objects":[{"draw":"insert","name":"/etc/x.dxf"}]}`:                                                    "by name",
		`{"objects":[{"draw":"insert","name":"DOOR","explode":true}]}`:                                           "in one piece",
		`{"objects":[{"draw":"line","points":[[0,0],[1,0]],"file":"x"}]}`:                                        "not available to agents",
		`{"layers":[{"name":"A-WALL"}],"objects":[{"draw":"line","points":[[0,0],[1,0]],"layer":"A-WALL"}]}`:     "layer.set",
	} {
		_, err := drawSteps(json.RawMessage(params), base)
		detail, _ := craftagent.AsRefusal(err).Detail.(map[string]string)
		if err == nil || !strings.Contains(detail["hint"], hint) {
			t.Errorf("%s: %v %v", params, err, detail)
		}
	}
}

// The base is a drawing with line 117; the result is a copy with more of it.
func TestADrawingIsSavedOnlyWithTheObjectsAskedFor(t *testing.T) {
	base := string(fixture(t, "dimension.dxf"))
	base = strings.ReplaceAll(base, "\r\n", "\n")
	draw := func(entity, handle, layer string) func(string) string {
		return func(s string) string {
			at := strings.Index(s, "ENTITIES\n") + len("ENTITIES\n")
			return s[:at] + "  0\n" + entity + "\n  5\n" + handle + "\n  8\n" + layer + "\n 10\n0\n 20\n0\n 11\n1\n 21\n1\n" + s[at:]
		}
	}
	add := func(handle, layer string) func(string) string { return draw("LINE", handle, layer) }
	const (
		bend   = `{"draw":"line","points":[[0,0],[1,0],[1,0],[1,1]]}`
		circle = `{"draw":"circle","center":[0,0],"radius":5}`
	)
	const one = `{"objects":[{"draw":"line","points":[[0,0],[1,1]]}]}`
	for name, c := range map[string]struct {
		params string
		change []func(string) string
		ok     bool
	}{
		"as asked":                     {one, []func(string) string{add("FFF1", "0")}, true},
		"nothing drawn":                {one, nil, false},
		"on another layer":             {one, []func(string) string{add("FFF1", "OTHER")}, false},
		"one more elsewhere":           {one, []func(string) string{add("FFF1", "0"), add("FFF2", "OTHER")}, false},
		"one of two":                   {`{"objects":[{"draw":"line","points":[[0,0],[1,1]]},{"draw":"line","points":[[0,0],[1,1]]}]}`, []func(string) string{add("FFF1", "0")}, false},
		"one more":                     {one, []func(string) string{add("FFF1", "0"), add("FFF2", "0")}, false},
		"a bent line":                  {`{"objects":[` + bend + `]}`, []func(string) string{add("FFF1", "0"), add("FFF2", "0")}, true},
		"a closed line":                {`{"objects":[{"draw":"line","points":[[0,0],[1,0],[1,1]],"closed":true}]}`, []func(string) string{add("FFF1", "0"), add("FFF2", "0"), add("FFF3", "0")}, true},
		"line and circle":              {`{"objects":[` + bend + `,` + circle + `]}`, []func(string) string{add("FFF1", "0"), add("FFF2", "0"), draw("CIRCLE", "FFF3", "0")}, true},
		"no circle, but a line of two": {`{"objects":[` + bend + `,` + circle + `]}`, []func(string) string{add("FFF1", "0"), add("FFF2", "0")}, false},
		"a circle for a line":          {one, []func(string) string{draw("CIRCLE", "FFF1", "0")}, false},
	} {
		result := base
		for _, change := range c.change {
			result = change(result)
		}
		if err := verify(drawTool, json.RawMessage(c.params), []byte(base), []byte(result)); (err == nil) != c.ok {
			t.Errorf("%s: %+v", name, craftagent.AsRefusal(err))
		}
	}
}
