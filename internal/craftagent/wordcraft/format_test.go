package wordcraft

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

func TestALookIsSavedOnlyAsAskedFor(t *testing.T) {
	const word = `{"paragraph":3,"text":"chat","font":"Arial","size":14,"color":"#1f4e79"}`
	const look = `"font":"Arial","size":14.0,"sizeCs":14.0,"color":{"Rgb":[31,78,121]}`
	runs := func(props string) string { return `[{"len":5},{"len":4,"props":{` + props + `}},{"len":7}]` }
	keep := func(extra ...string) func(map[string]any) {
		return func(d map[string]any) { body(d)[3] = para("Keep chat files.", extra...) }
	}
	whole := func(props string) func(map[string]any) {
		return keep("runs", `[{"len":16,"props":{`+props+`}}]`, "mark", `{`+props+`}`)
	}
	marked := func(props, mark string) func(map[string]any) {
		return keep("runs", `[{"len":16,"props":{`+props+`}}]`, "mark", `{`+mark+`}`)
	}
	const lost = craftagent.ReasonLostFidelity
	for name, c := range map[string]struct {
		params string
		change func(map[string]any)
		want   string
	}{
		"size":                        {`{"paragraph":3,"size":14}`, whole(`"size":14,"sizeCs":14`), ""},
		"size, another for Arabic":    {`{"paragraph":3,"size":14}`, whole(`"size":14,"sizeCs":72`), lost},
		"size, none for Arabic":       {`{"paragraph":3,"size":14}`, whole(`"size":14`), lost},
		"not bold":                    {`{"paragraph":3,"bold":false}`, whole(`"bold":false,"boldCs":false`), ""},
		"not bold, bold for Arabic":   {`{"paragraph":3,"bold":false}`, whole(`"bold":false,"boldCs":true`), lost},
		"not bold, left to the style": {`{"paragraph":3,"bold":false}`, whole(``), lost},
		"italic, not for Arabic":      {`{"paragraph":3,"italic":true}`, whole(`"italic":true,"italicCs":false`), lost},
		"not struck":                  {`{"paragraph":3,"strike":false}`, whole(`"strike":false,"doubleStrike":false`), ""},
		"not struck, struck twice":    {`{"paragraph":3,"strike":false}`, whole(`"strike":false,"doubleStrike":true`), lost},
		"struck, and twice":           {`{"paragraph":3,"strike":true}`, whole(`"strike":true,"doubleStrike":true`), lost},
		"font":                        {`{"paragraph":3,"font":"Arial"}`, whole(`"font":"Arial"`), ""},
		"font, another for Arabic":    {`{"paragraph":3,"font":"Arial"}`, whole(`"font":"Arial","fontCs":"Courier New"`), lost},
		"font, the theme's over it":   {`{"paragraph":3,"font":"Arial"}`, whole(`"font":"Arial","fontAsciiTheme":"minorHAnsi"`), lost},
		"font, another in the mark":   {`{"paragraph":3,"font":"Arial"}`, marked(`"font":"Arial"`, `"font":"Courier New"`), lost},
		"font, not in the mark":       {`{"paragraph":3,"font":"Arial"}`, marked(`"font":"Arial"`, ``), lost},
		"size, another in the mark":   {`{"paragraph":3,"size":14}`, marked(`"size":14,"sizeCs":14`, `"size":14,"sizeCs":72`), lost},
		"as asked":                    {word, keep("runs", runs(look)), ""},
		"not done":                    {word, func(map[string]any) {}, craftagent.ReasonLostFidelity},
		"another size":                {word, keep("runs", runs(`"font":"Arial","size":12.0,"color":{"Rgb":[31,78,121]}`)), craftagent.ReasonLostFidelity},
		"another colour":              {word, keep("runs", runs(`"font":"Arial","size":14.0,"color":{"Rgb":[31,78,120]}`)), craftagent.ReasonLostFidelity},
		"another look also":           {word, keep("runs", runs(look+`,"bold":true`)), craftagent.ReasonLostFidelity},
		"the text beside also":        {word, keep("runs", `[{"len":9,"props":{`+look+`}},{"len":7}]`), craftagent.ReasonLostFidelity},
		"the text also": {word, func(d map[string]any) {
			body(d)[3] = para("Keep CHAT files.", "runs", runs(look))
		}, craftagent.ReasonLostFidelity},
		"another paragraph also": {word, func(d map[string]any) {
			keep("runs", runs(look))(d)
			body(d)[1] = para("Second paragraph!")
		}, craftagent.ReasonLostFidelity},
		"the page also":     {word, keep("runs", runs(look), "props", `{"pageBreakBefore":true}`), craftagent.ReasonLostFidelity},
		"centred":           {`{"paragraph":3,"align":"center"}`, keep("props", `{"align":"center"}`), ""},
		"not centred":       {`{"paragraph":3,"align":"center"}`, keep("props", `{"align":"right"}`), craftagent.ReasonLostFidelity},
		"centred and moved": {`{"paragraph":3,"align":"center"}`, keep("props", `{"align":"center","indent":{"left":36}}`), craftagent.ReasonLostFidelity},
		"whole, with its mark": {`{"paragraph":3,"color":"auto","bold":false}`,
			whole(`"color":"Auto","bold":false,"boldCs":false`), ""},
		"part, with the mark": {word, keep("runs", runs(look), "mark", `{`+look+`}`), craftagent.ReasonLostFidelity},
	} {
		t.Run(name, func(t *testing.T) {
			d := base()
			c.change(d)
			err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "format_text"},
				craftagent.Call{Params: json.RawMessage(c.params)}, raw(t, base()), raw(t, d))
			if got := reason(err); got != c.want {
				t.Fatalf("got %q, want %q: %v", got, c.want, err)
			}
		})
	}
}

// A named font takes the place of the font alone: what is there for other
// scripts, and the rest of the look, stays.
func TestALookKeepsTheRestOfTheOldOne(t *testing.T) {
	const old = `"font":"Cambria","fontCs":"Courier New","fontEa":"SimSun","doubleStrike":true,"size":12,"sizeCs":15`
	const rest = `"doubleStrike":true,"size":12,"sizeCs":15`
	doc := func(props string) []byte {
		d := base()
		body(d)[3] = para("Keep chat files.", "runs", `[{"len":16,"props":{`+props+`}}]`, "mark", `{`+props+`}`)
		return raw(t, d)
	}
	for props, want := range map[string]string{
		`"font":"Arial","fontCs":"Courier New","fontEa":"SimSun",` + rest:                                   "",
		`"font":"Arial","fontCs":"Arial","fontEa":"SimSun",` + rest:                                         craftagent.ReasonLostFidelity,
		`"font":"Arial","fontCs":"Courier New",` + rest:                                                     craftagent.ReasonLostFidelity,
		`"font":"Arial","fontAsciiTheme":"minorHAnsi","fontCs":"Courier New","fontEa":"SimSun",` + rest:     craftagent.ReasonLostFidelity,
		`"font":"Arial","fontCs":"Courier New","fontEa":"SimSun","doubleStrike":true,"size":12,"sizeCs":12`: craftagent.ReasonLostFidelity,
	} {
		err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "format_text"},
			craftagent.Call{Params: json.RawMessage(`{"paragraph":3,"font":"Arial"}`)}, doc(old), doc(props))
		if got := reason(err); got != want {
			t.Errorf("%s: got %q, want %q: %v", props, got, want, err)
		}
	}
}

func TestALookIsPlannedOrRefused(t *testing.T) {
	d := base()
	d["body"] = append(body(d), para(""))
	m, err := parseModel(raw(t, d))
	if err != nil {
		t.Fatal(err)
	}
	for params, want := range map[string]string{
		`{"paragraph":3,"text":"chat","font":"Arial","size":10.5,"color":"#1f4e79","align":"center"}`: `[{"command":"select.range","params":{"anchor":{"block":3,"off":5},"focus":{"block":3,"off":9}}},` +
			`{"command":"format.set","params":{"props":{"color":"1F4E79","font":"Arial","size":10.5}}},` +
			`{"command":"caret.set","params":{"pos":{"block":3,"off":0}}},{"command":"para.align","params":{"value":"center"}}]`,
		`{"paragraph":3,"text":"Keep","strike":false}`: `[{"command":"select.range","params":{"anchor":{"block":3,"off":0},"focus":{"block":3,"off":4}}},` +
			`{"command":"format.set","params":{"props":{"doubleStrike":false,"strike":false}}}]`,
		`{"paragraph":4,"align":"right"}`: `[{"command":"caret.set","params":{"pos":{"block":4,"off":0}}},{"command":"para.align","params":{"value":"right"}}]`,
	} {
		p, err := planFormat(m, json.RawMessage(params))
		if got, _ := json.Marshal(p.commands); err != nil || string(got) != want {
			t.Errorf("%s: %s %v", params, got, err)
		}
	}
	for _, params := range []string{
		`{"paragraph":3}`, `{"paragraph":3,"size":10.3}`, `{"paragraph":3,"size":0}`, `{"paragraph":3,"size":401}`, `{"paragraph":3,"color":"red"}`,
		`{"paragraph":3,"color":"1F4E79"}`, `{"paragraph":3,"font":""}`, `{"paragraph":3,"align":"middle"}`, `{"paragraph":3,"text":"chat","align":"center"}`,
		`{"paragraph":4,"size":12}`, `{"paragraph":99,"align":"center"}`,
	} {
		if _, err := planFormat(m, json.RawMessage(params)); reason(err) != craftagent.ReasonInvalid {
			t.Errorf("%s: %v", params, err)
		}
	}
}
