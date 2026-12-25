package sheetedit

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func ruleBook() sheetproof.Outline {
	book := outline()
	spot := func(a string, relative bool) sheetproof.RuleSpot {
		area, _ := sheetproof.ParseArea(a)
		return sheetproof.RuleSpot{Areas: []sheetproof.Area{area}, Relative: relative}
	}
	book.Sheets[0].Rules = sheetproof.Rules{Formats: []sheetproof.RuleSpot{spot("B2:B9", false), spot("C2:C9", true)}, Validations: []sheetproof.RuleSpot{spot("E2:E9", false)}}
	return book
}

func TestRulesAreRefusedByName(t *testing.T) {
	format := func(s string) string { return `"conditional_formats":[` + s + `]` }
	valid := func(s string) string { return `"validations":[` + s + `]` }
	long := `"` + strings.Repeat("a", 200) + `","` + strings.Repeat("b", 55) + `"`
	for request, want := range map[string]string{
		format(`{"range":"B:B","when":"duplicate","bold":true}`):                           "conditional_formats[0].range: an area",
		format(`{"range":"B2"}`):                                                           "conditional_formats[0].when: say when",
		format(`{"range":"B2","when":"icons","bold":true}`):                                "conditional_formats[0].when: it is one of greater, less",
		format(`{"range":"B2","when":"greater","value":1}`):                                "conditional_formats[0]: say how the cells look",
		format(`{"range":"B2","when":"greater","value":"x","bold":true}`):                  "conditional_formats[0].value: a number is needed",
		format(`{"range":"B2","when":"equal","value":"=C2","bold":true}`):                  "conditional_formats[0].value: to compare with another cell",
		format(`{"range":"B2","when":"greater","bold":true}`):                              "conditional_formats[0].value: a number",
		format(`{"range":"B2","when":"between","value":5,"bold":true}`):                    "conditional_formats[0].to: a number",
		format(`{"range":"B2","when":"between","value":5,"to":1,"bold":true}`):             "conditional_formats[0].to: it must not be less",
		format(`{"range":"B2","when":"less","value":5,"to":1,"bold":true}`):                "conditional_formats[0].to: it goes only with between",
		format(`{"range":"B2","when":"contains","value":"a*","bold":true}`):                "conditional_formats[0].value: ?, * and ~",
		format(`{"range":"B2","when":"top","value":2.5,"bold":true}`):                      "conditional_formats[0].value: say how many",
		format(`{"range":"B2","when":"top","value":101,"percent":true,"bold":true}`):       "conditional_formats[0].value: say how many: a whole number from 1 to 100",
		format(`{"range":"B2","when":"formula","value":"B2>1","bold":true}`):               "conditional_formats[0].value: a formula starting with =",
		format(`{"range":"B2","when":"formula","value":"=Hidden!B2>1","bold":true}`):       "conditional_formats[0].value: a rule can read only cells of its own sheet",
		format(`{"range":"B2","when":"formula","value":"=BAD(1)","bold":true}`):            "conditional_formats[0].value: not allowed",
		format(`{"range":"B2","when":"formula","value":"=SUM(T[a])>1","bold":true}`):       "conditional_formats[0].value: a rule can't name the columns of a table",
		format(`{"range":"B2","when":"scale","colors":["#112233"]}`):                       "conditional_formats[0].colors: two colours",
		format(`{"range":"B2","when":"scale","colors":["#112233","red"]}`):                 "conditional_formats[0].colors[1]: a colour",
		format(`{"range":"B2","when":"scale","colors":["#112233","#112233"],"bold":true}`): "conditional_formats[0].colors: a scale takes only colors",
		format(`{"range":"B2","clear":true,"bold":true}`):                                  "conditional_formats[0].clear: it takes",
		format(`{"range":"H2","clear":true}`):                                              "conditional_formats[0].range: no conditional format",
		format(`{"range":"C2:C5","clear":true}`):                                           "conditional_formats[0].range: a conditional format that covers these cells also covers others (C2:C9)",
		format(`{"range":"B2:B5","clear":true}`):                                           "conditional_formats[0].range: a conditional format that covers these cells also covers others (B2:B9)",
		format(`{"range":"B9:B12","when":"duplicate","bold":true}`):                        "conditional_formats[0].range: it takes only a part of the merged area A9:B9",
		valid(`{"range":"B2"}`):                                                                             "validations[0].allow: say what",
		valid(`{"range":"B2","allow":"list"}`):                                                              "validations[0].items: a list needs either",
		valid(`{"range":"B2","allow":"list","items":["a"],"from":"A1:A2"}`):                                 "validations[0].items: a list needs either",
		valid(`{"range":"B2","allow":"list","items":["a","b, c"]}`):                                         "validations[0].items[1]: a comma would make two items",
		valid(`{"range":"B2","allow":"list","items":[` + long + `]}`):                                       "validations[0].items: Excel takes at most 255 characters for all items with the commas between them, these have 256",
		valid(`{"range":"B2","allow":"list","from":"A1:B2"}`):                                               "validations[0].from: cells of one column",
		valid(`{"range":"B2","allow":"list","from":"Nope!A1:A2"}`):                                          `validations[0].from: there is no sheet "Nope"`,
		valid(`{"range":"B2","allow":"whole","value":1}`):                                                   "validations[0].is: say how",
		valid(`{"range":"B2","allow":"whole","is":"greater","value":1.5}`):                                  "validations[0].value: a whole number",
		valid(`{"range":"B2","allow":"date","is":"greater","value":46053}`):                                 "validations[0].value: a date is written",
		valid(`{"range":"B2","allow":"date","is":"between","value":"2026-02-01","to":"2026-01-01"}`):        "validations[0].to: it must not be less",
		valid(`{"range":"B2","allow":"text_length","is":"less","value":-1}`):                                "validations[0].value: a cell holds",
		valid(`{"range":"B2:B5","allow":"list","items":["a"]},{"range":"B5","allow":"list","items":["b"]}`): "validations[1].range: it shares cells with sheets[0].validations[0]",
		valid(`{"range":"H2","clear":true}`):                                                                "validations[0].range: no validation",
		`"delete":true,` + valid(`{"range":"E2","clear":true}`):                                             "delete: a deleted sheet takes no other change",
	} {
		r, err := Parse(json.RawMessage(`{"sheets":[{"sheet":"Data",`+request+`}]}`), func(f string) string {
			if strings.Contains(f, "BAD") {
				return "not allowed"
			}
			return ""
		})
		if err == nil {
			_, err = r.Plan(ruleBook(), nil)
		}
		var p *Problem
		if !errors.As(err, &p) || !strings.HasPrefix(p.Error(), "sheets[0]."+want) {
			t.Errorf("%s\n got %v\nwant sheets[0].%s", request, err, want)
		}
	}
	for field, request := range map[string]string{"conditional_formats": format(`{"range":"B2","when":"duplicate","bold":true}`), "validations": valid(`{"range":"E2","clear":true}`)} {
		request = `{"sheets":[{"sheet":"Data",` + request + `}]}`
		book := ruleBook()
		book.Sheets[0].Rules.NewerFormats, book.Sheets[0].Rules.NewerValidations = true, true
		if _, err := planOf(t, book, request); err == nil || !strings.HasPrefix(err.Error(), "sheets[0]."+field+": ") {
			t.Errorf("newer rules: %v", err)
		}
		book = ruleBook()
		book.Sheets[0].Locks.On = true
		var p *Problem
		if _, err := planOf(t, book, request); !errors.As(err, &p) || !p.Locked || p.Param != "sheets[0]."+field {
			t.Errorf("protected: %v", err)
		}
	}
}

func TestRulesArePlanned(t *testing.T) {
	plan, err := planOf(t, ruleBook(), `{"sheets":[{"sheet":"Data","name":"D","conditional_formats":[
	  {"range":"H2:H9","when":"greater","value":5,"fill":"#ffc7ce","bold":true},{"range":"H2:H9","when":"equal","value":"a \"b\"","color":"#112233"},{"range":"B2:B9","clear":true},{"range":"J2:J9","when":"scale","colors":["#111111","#222222"]}],
	 "validations":[{"range":"E2:E5","allow":"list","from":"table!a2:a9"},{"range":"F2","allow":"list","items":["Yes","No"],"message":"Pick"},{"range":"G2:G9","allow":"date","is":"between","value":"2026-01-31","to":"=TODAY()"},{"range":"E9","clear":true},{"range":"H2","allow":"list","from":"D!$A$3"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range plan.Commands[1 : len(plan.Commands)-1] {
		raw, _ := json.Marshal(c.Params)
		got = append(got, c.ID+" "+strings.ReplaceAll(string(raw), `\u003e`, ">"))
	}
	// The first format listed goes last: the engine puts each above the others.
	want := []string{
		`home.clearRules {"range":"'D'!B2:B9"}`,
		`home.conditionalFormat {"range":"'D'!J2:J9","rule":{"stops":[{"color":"#111111","type":"min"},{"color":"#222222","type":"max"}],"type":"colorScale"}}`,
		`home.conditionalFormat {"range":"'D'!H2:H9","rule":{"operator":"equal","style":{"font":{"color":"#112233"}},"type":"cellIs","value":"\"a \"\"b\"\"\""}}`,
		`home.conditionalFormat {"range":"'D'!H2:H9","rule":{"operator":"greater","style":{"fill":"#FFC7CE","font":{"bold":true}},"type":"cellIs","value":5}}`,
		`data.validation {"clear":true,"range":"'D'!E9","type":"any"}`,
		`data.validation {"dropdown":true,"errorStyle":"stop","formula1":"='Table'!$A$2:$A$9","ignoreBlank":true,"range":"'D'!E2:E5","type":"list"}`,
		`data.validation {"dropdown":true,"errorStyle":"stop","formula1":"\"Yes,No\"","ignoreBlank":true,"inputMessage":"Pick","range":"'D'!F2","type":"list"}`,
		`data.validation {"errorStyle":"stop","formula1":"=DATE(2026,1,31)","formula2":"=TODAY()","ignoreBlank":true,"operator":"between","range":"'D'!G2:G9","type":"date"}`,
		`data.validation {"dropdown":true,"errorStyle":"stop","formula1":"=$A$3","ignoreBlank":true,"range":"'D'!H2","type":"list"}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	s := plan.Change.Sheets[0]
	if len(s.Rules) != 4 || s.Rules[0].Kind != "" || s.Rules[1].Operator != "greaterThan" || s.Rules[2].Values[0] != `a "b"` || s.Rules[3].Kind != "colorScale" {
		t.Errorf("%+v", s.Rules)
	}
	if len(s.Validations) != 5 || s.Validations[0].Type != "" || s.Validations[1].Values[0] != sheetproof.Formula("'Table'!$A$2:$A$9") || s.Validations[2].Values[0] != "Yes,No" {
		t.Errorf("%+v", s.Validations)
	}
	if s := strings.Join(plan.Deleted, "; "); s != "the conditional formats of 'D'!B2:B9; the validation that was on 'D'!E9; the validation that was on 'D'!E2:E5" {
		t.Errorf("deleted %s", s)
	}
	if !json.Valid([]byte(Schema)) {
		t.Error("the schema can't be read")
	}
}
