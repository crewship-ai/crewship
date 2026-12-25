package sheetedit

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

const printSchema = `"print":{"type":"object","additionalProperties":false,"description":"How the sheet prints. What you leave out stays.","properties":{"orientation":{"type":"string","enum":["portrait","landscape"]},"paper":{"type":"string","enum":["A3","A4","A5","Legal","default"],"description":"default: the paper set in the printer of whoever prints; tell the person so. Letter can't be saved: use default, and tell the person to choose Letter in the printer."},"fit":{"type":"string","enum":["width","page","off"],"description":"width: as wide as one page and as many pages long as it takes. page: all on one page, which makes a long list tiny. off: at its own scale."},"area":{"type":"string","description":"The only cells to print: columns such as A:F, which take in rows added later, or cells such as A1:F40, which do not. none for the whole sheet. Leave it out unless something must stay off the paper."},"repeat_rows":{"type":"string","description":"The headings to repeat on every page: 1 or 1:2, or none."}}},`

const none = "none"

var repeatedRows = regexp.MustCompile(`^\$?([1-9][0-9]{0,6})(?::\$?([1-9][0-9]{0,6}))?$`)

var printedColumns = regexp.MustCompile(`^\$?([A-Za-z]{1,3}):\$?([A-Za-z]{1,3})$`)

// maxRepeated: with more rows on every page there is no room for the others. It
// holds for what is asked for here only. Rows put in between repeated ones may
// make them more: refusing the rows for that would help nobody.
const maxRepeated = 20

// print reads how a sheet's entry wants it printed.
func (p *parser) print(at string, in rawSheet) (*sheetproof.Print, error) {
	if len(in.Print) == 0 || string(in.Print) == "null" {
		return nil, nil
	}
	at += ".print"
	if in.Delete {
		return nil, problem(at, "a deleted sheet takes no other change")
	}
	var raw struct {
		Orientation *string `json:"orientation"`
		Paper       *string `json:"paper"`
		Fit         *string `json:"fit"`
		Area        *string `json:"area"`
		RepeatRows  *string `json:"repeat_rows"`
	}
	if err := strict(at, in.Print, &raw); err != nil {
		return nil, err
	}
	out := &sheetproof.Print{Ref: at}
	if raw.Orientation != nil {
		v, err := oneOf(at+".orientation", *raw.Orientation, "portrait", "landscape")
		if err != nil {
			return nil, err
		}
		landscape := *v == "landscape"
		out.Landscape = &landscape
	}
	var err error
	if raw.Paper != nil {
		if strings.EqualFold(*raw.Paper, "Letter") {
			return nil, problem(at+".paper", "Letter can't be saved in a workbook here. Give default: the printer then decides the paper. Tell the person to choose Letter in the printer when they print")
		}
		if out.Paper, err = oneOf(at+".paper", *raw.Paper, "A3", "A4", "A5", "Legal", sheetproof.PaperDefault); err != nil {
			return nil, err
		}
	}
	if raw.Fit != nil {
		if out.Fit, err = oneOf(at+".fit", *raw.Fit, sheetproof.FitWidth, sheetproof.FitPage, sheetproof.FitOff); err != nil {
			return nil, err
		}
	}
	if raw.Area != nil {
		out.Area = &sheetproof.Area{}
		if !strings.EqualFold(strings.TrimSpace(*raw.Area), none) {
			if m := printedColumns.FindStringSubmatch(strings.TrimSpace(*raw.Area)); m != nil {
				from, _ := sheetproof.ParseArea(strings.ToUpper(m[1]) + "1")
				to, _ := sheetproof.ParseArea(strings.ToUpper(m[2]) + "1")
				if from.Col1 < 1 || to.Col1 < from.Col1 || to.Col1 > maxCols {
					return nil, problem(at+".area", "no such columns")
				}
				*out.Area = sheetproof.WholeColumns(from.Col1, to.Col1)
			} else if *out.Area, err = p.area(at+".area", *raw.Area); err != nil {
				return nil, err
			}
		}
	}
	if raw.RepeatRows != nil {
		out.Rows = &[2]int{}
		if text := strings.TrimSpace(*raw.RepeatRows); !strings.EqualFold(text, none) {
			m := repeatedRows.FindStringSubmatch(text)
			if m == nil {
				return nil, problem(at+".repeat_rows", "rows are needed, such as 1 or 1:2, or none")
			}
			from, _ := strconv.Atoi(m[1])
			to := from
			if m[2] != "" {
				to, _ = strconv.Atoi(m[2])
			}
			switch {
			case to < from || to > maxRows:
				return nil, problem(at+".repeat_rows", "no such rows")
			case to-from >= maxRepeated:
				return nil, problem(at+".repeat_rows", "at most %d rows can be repeated on every page", maxRepeated)
			}
			*out.Rows = [2]int{from, to}
		}
	}
	if *out == (sheetproof.Print{Ref: at}) {
		return nil, nil
	}
	return out, nil
}

// print sets how the sheet prints.
func (p *planner) print(t *target) error {
	e := t.entry
	// The engine writes the area of a sheet with a comma in its name and loses it
	// when it opens the file again.
	if strings.Contains(t.name(), ",") {
		switch asked := e.print != nil && e.print.Area != nil; {
		case asked && *e.print.Area != (sheetproof.Area{}):
			return problem(e.print.Ref+".area", "a sheet with a comma in its name would lose its print area at the next change; give the sheet another name")
		case !asked && t.before != t.name() && t.outline != nil && t.outline.Printed().Area != "":
			return problem(e.param+".name", "this sheet has a print area, which it would lose with a comma in its name; leave the comma out")
		}
	}
	if e.print == nil {
		return nil
	}
	do := func(field string, params map[string]any) {
		params["sheet"] = t.name()
		p.do(e.print.Ref+"."+field, "pageLayout.pageSetup", params)
	}
	if v := e.print.Landscape; v != nil {
		do("orientation", map[string]any{"orientation": map[bool]string{true: "landscape", false: "portrait"}[*v]})
	}
	if v := e.print.Paper; v != nil {
		paper := *v
		if paper == sheetproof.PaperDefault {
			paper = "Letter" // which the engine writes by naming no paper
		}
		do("paper", map[string]any{"paper": paper})
	}
	if v := e.print.Fit; v != nil {
		// With fitToPage beside them the engine takes one page both ways.
		do("fit", map[string]map[string]any{
			sheetproof.FitWidth: {"fitWidth": 1, "fitHeight": 0},
			sheetproof.FitPage:  {"fitWidth": 1, "fitHeight": 1},
			sheetproof.FitOff:   {"fitToPage": false},
		}[*v])
	}
	if v := e.print.Area; v != nil {
		text := ""
		if v.Columns() {
			text = sheetproof.ColumnName(v.Col1) + ":" + sheetproof.ColumnName(v.Col2)
		} else if *v != (sheetproof.Area{}) {
			text = v.String()
		}
		do("area", map[string]any{"printArea": text})
	}
	if v := e.print.Rows; v != nil {
		text := ""
		if *v != [2]int{} {
			text = strconv.Itoa(v[0]) + ":" + strconv.Itoa(v[1])
		}
		do("repeat_rows", map[string]any{"titleRows": text})
	}
	t.changes.Print = e.print
	return nil
}

// prints says how a sheet of the saved file prints.
func prints(s sheetproof.Printed) string {
	out := []string{"portrait"}
	if s.Landscape {
		out[0] = "landscape"
	}
	paper := "another paper size"
	for name, number := range sheetproof.Papers {
		if number == s.Paper {
			paper = name
		}
	}
	if paper == sheetproof.PaperDefault {
		paper = "paper set by the printer"
	}
	out = append(out, paper)
	switch s.Fit {
	case sheetproof.FitWidth:
		out = append(out, "one page wide")
	case sheetproof.FitPage:
		out = append(out, "all on one page")
	}
	if s.Area != "" {
		out = append(out, "only "+s.Area)
		if s.Outside {
			out = append(out, "which leaves out cells that hold something: tell the person")
		}
	}
	if s.Titles != "" {
		out = append(out, "on every page "+s.Titles)
	}
	return strings.Join(out, ", ")
}
