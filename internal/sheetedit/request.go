// Package sheetedit changes a whole workbook in one step: sheets, cells,
// formats, widths, merged cells and charts, from one request.
//
// The request becomes a list of engine commands and, beside it, the exact
// result the file must hold (sheetproof.Change). The engine runs once in a
// process of its own. Its file is kept only when it holds that result and
// nothing else changed, and when a second, clean run calculates the same.
package sheetedit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// Limits of one request. The comparison has its own above them.
const (
	maxSheets    = 50
	maxCells     = 10_000
	maxFormatted = 50_000
	maxRows      = 1_000
	maxCols      = 200
	maxItems     = 200 // formats, widths, merged areas, charts
	maxText      = 32_767
	maxName      = 31
	maxTitle     = 255
)

// Problem is what is wrong with a request: which parameter and why, so the
// caller can put it right.
type Problem struct {
	Param string `json:"param"`
	Why   string `json:"why"`
	// Locked: a protection of the workbook forbids it, not the request itself.
	Locked bool `json:"-"`
}

func (p *Problem) Error() string { return p.Param + ": " + p.Why }

func problem(param, format string, args ...any) error {
	return &Problem{Param: param, Why: fmt.Sprintf(format, args...)}
}

// Request is a checked request. Checking it against a workbook is Plan's work.
type Request struct {
	sheets []sheetEntry
	// inPlace: the change goes into the workbook's own file, not through the engine.
	inPlace bool
}

type sheetEntry struct {
	param   string
	from    string // the sheet's name now, "" for a new one
	name    string // its name afterwards
	deleted bool
	place   int // its place afterwards, 1-based; 0 stays
	hidden  *bool
	tab     *string
	freeze  *sheetproof.Freeze
	cells   []cellBlock
	formats []formatEntry
	widths  []sheetproof.Width
	merge   []sheetproof.Area
	unmerge []sheetproof.Area
	charts  []chartEntry
	lines   []linesEntry
	rules   rulesEntry
	arrange arrangeEntry
	print   *sheetproof.Print
}

type cellBlock struct {
	param    string
	col, row int
	values   [][]any // nil, bool, float64, string or sheetproof.Formula
}

type formatEntry struct {
	param string
	sheetproof.Format
}

type chartEntry struct {
	param  string
	number int // which chart of the sheet, 1-based; 0 is a new one
	delete bool
	moveTo string
	title  *string
	kind   string
	chartData
	at *sheetproof.Area
}

// chartData are the cells a chart shows, see sheetproof.Chart.
type chartData struct {
	sheet  string
	data   sheetproof.Area
	skip   []int
	across bool
}

const (
	formatsSchema = `"formats":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["range"],"properties":{"range":{"type":"string","description":"B2:B40, not B:B"},"number":{"type":"string","description":"A number format, such as #,##0.00 \"Kč\", 0% or d.m.yyyy."},"bold":{"type":"boolean"},"italic":{"type":"boolean"},"underline":{"type":"boolean"},"color":{"type":"string","description":"#RRGGBB"},"fill":{"type":"string","description":"#RRGGBB or none"},"font":{"type":"string"},"size":{"type":"number"},"align":{"type":"string","enum":["left","center","right"]},"valign":{"type":"string","enum":["top","center","bottom"]},"wrap":{"type":"boolean"},"border":{"type":"string","enum":["all","outside","top","bottom"]},"border_style":{"type":"string","enum":["thin","medium","thick","dashed","dotted","double"]},"border_color":{"type":"string"}}}},`
	widthsSchema  = `"widths":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["columns","chars"],"properties":{"columns":{"type":"string","description":"B or B:D"},"chars":{"type":"number","description":"Width in characters."}}}},`
)

// Schema is the input of the tool.
const Schema = `{"type":"object","additionalProperties":false,"required":["sheets"],"properties":{"sheets":{"type":"array","minItems":1,"maxItems":50,"description":"One entry for each sheet you add or change; leave the others out.","items":{"type":"object","additionalProperties":false,"properties":{` +
	`"sheet":{"type":"string","description":"The existing sheet to change. Leave out for a new sheet."},` +
	`"name":{"type":"string","maxLength":31,"description":"A new sheet's name, or the new name of sheet."},` +
	`"delete":{"type":"boolean"},"position":{"type":"integer","minimum":1,"description":"Its place among the sheets, 1 is first."},"hidden":{"type":"boolean"},` +
	`"tab_color":{"type":"string","description":"#RRGGBB"},"freeze":{"type":"string","description":"The first cell that scrolls: A2 keeps row 1 in view. A1 keeps nothing."},` +
	`"insert_rows":{"type":"array","description":"Rows are put in and deleted before anything else in this entry is done, and all four of these name rows and columns as the sheet has them now. Every address in cells, formats, merge, charts and the others is one after that.","items":{"type":"object","additionalProperties":false,"required":["before"],"properties":{"before":{"type":"integer","description":"The row they go in before."},"count":{"type":"integer","minimum":1,"description":"How many, 1 when left out."}}}},` +
	`"insert_columns":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["before"],"properties":{"before":{"type":"string","description":"The column they go in before, such as C."},"count":{"type":"integer","minimum":1}}}},` +
	`"delete_rows":{"type":"array","items":{"type":"string"},"description":"5 or 5:7"},"delete_columns":{"type":"array","items":{"type":"string"},"description":"C or C:E"},` +
	`"cells":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["at","values"],"properties":{"at":{"type":"string","description":"The first cell, such as A1."},"values":{"type":"array","items":{"type":"array"},"description":"Rows of values. Text starting with = is a formula, in English with commas. Other text stays exactly as given, so give numbers as numbers, of at most 15 significant digits, and a date as =DATE(2026,1,31). null or \"\" empties the cell, ISBLANK is then true."}}}},` +
	formatsSchema +
	widthsSchema +
	`"merge":{"type":"array","items":{"type":"string"}},"unmerge":{"type":"array","items":{"type":"string"}},` +
	rulesSchema +
	sortSchema + filterSchema +
	printSchema +
	`"charts":{"type":"array","items":{"type":"object","additionalProperties":false,"properties":{"chart":{"type":"integer","minimum":1,"description":"Which existing chart of this sheet. Leave out for a new chart."},"type":{"type":"string","enum":["column","bar","line","pie","doughnut","area"]},"title":{"type":"string","description":"Required for a new chart."},"data":{"type":"string","description":"The labels and values with their headings, on any sheet: 'Data'!A1:B5. Columns that are not beside each other: A1:A6,D1:D6. Its first row holds the names, its first column the labels, which may be years. Dates there must be text. With chart it is the new data of that chart, which keeps its place, size and title."},"at":{"type":"string","description":"Required for a new chart: the cell of this sheet under its upper left corner."},"move_to":{"type":"string","description":"The sheet to move an existing chart to."},"delete":{"type":"boolean"}}}}}}}}}`

// Description says what the tool does and what it leaves to others.
const Description = "Build or change a workbook in one call and one saved version: name, add, move, hide and delete sheets, write values and formulas, format cells, set column widths, merge cells, put in and delete rows and columns, freeze rows, set how a sheet prints, and add, move, rename or delete charts on any sheet, or show other data in one. Put everything the person asked for into one call. A row written right under a table, or a column right beside it, takes the look of the cells next to it; a row also takes their number format, a column does not: give it in formats. What you give in formats wins. Only for a workbook made in Crewship. It keeps to the workbook's protection and is stricter than Excel: where a sheet locks objects it changes no chart, also not one unlocked by itself. Put in rows and columns with insert_rows and insert_columns: formulas, charts, names and formats move along. Rows put in right under a list and above its total are counted by the total, and the answer names every range that grew; write the formulas of the new rows yourself. Delete rows and columns only when the person asked for it. A workbook with a pivot table, a formula that spills over several cells or one shared by several cells takes neither. It adds conditional formats and data validation: a drop-down list, limits on numbers, dates and text length. The first conditional format listed wins, and new ones win over those the sheet has. A validation replaces the one its cells had and does not check what is in them already. It makes no icon sets or data bars. It changes the type of a chart in place, sorts a list and sets a filter; a sort goes in a call of its own. For language-dependent order use sort.language (cs, sk or en) from the data. Never guess. Ask the person if unsure. Case alone does not break ties. Equal keys keep their order and blanks come last. It does not make pivot tables. The answer lists what is saved, checked against the saved file: do not read it again to check it. What it deletes is listed by name: tell the person. stored_as_text names texts that look like numbers: send the number itself if one was meant. A refusal names the parameter and the reason; nothing was saved then."

// InPlaceSchema and InPlaceDescription are the tool for a workbook another
// program made: only what is written into its own file (internal/sheetpatch).
var InPlaceSchema = `{"type":"object","additionalProperties":false,"required":["sheets"],"properties":{"sheets":{"type":"array","minItems":1,"maxItems":50,"description":"One entry for each sheet you change; leave the others out.","items":{"type":"object","additionalProperties":false,"required":["sheet"],"properties":{` +
	`"sheet":{"type":"string","description":"The sheet to change."},"freeze":{"type":"string","description":"The first cell that scrolls: A2 keeps row 1 in view. A1 keeps nothing."},` +
	formatsSchema + widthsSchema + sortSchema + strings.TrimSuffix(filterSchema, ",") + `}}}}}`

const InPlaceDescription = "Sort or filter a list, or change how a workbook looks, in one call and one saved version: number formats, fonts, colours, borders, alignment, column widths, the rows and columns kept in view and the filter of a list, on any of its sheets. Always sort with sort, never by writing the rows again. Put every such change the person asked for into one call; only a sort goes in a call of its own. This workbook came from another program: its values and formulas stay as they are, and what cells hold is changed with the other tools. Freezing also scrolls that sheet to its start and selects its first cell that scrolls. A filter hides rows and deletes none: tell the person. A sort moves whole rows of the list with their formats; the list must have no formulas, merged cells or conditional formats. Texts with Czech or Slovak letters need sort.language (cs, sk or en) from the data. Never guess. Ask the person if unsure. Equal keys keep their order and blanks come last. The answer lists what is saved, checked against the saved file: do not read it again to check it. A refusal names the parameter and the reason; nothing was saved then."

// strict reads an object with known fields only and says which one is wrong.
func strict(param string, raw json.RawMessage, into any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	d.UseNumber()
	err := d.Decode(into)
	var wrong *json.UnmarshalTypeError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &wrong):
		at := param
		if wrong.Field != "" {
			at = join(param, wrong.Field)
		}
		return problem(at, "a %s is needed here, not a %s", kindName(wrong.Type), wrong.Value)
	default:
		if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			var known []string
			t := reflect.TypeOf(into).Elem()
			for i := 0; i < t.NumField(); i++ {
				known = append(known, t.Field(i).Tag.Get("json"))
			}
			return problem(param, "it has no field %s; it takes %s", name, strings.Join(known, ", "))
		}
		return problem(param, "it can't be read")
	}
}

func join(param, field string) string {
	if param == "" {
		return field
	}
	return param + "." + field
}

func kindName(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Slice:
		return "list"
	case reflect.Struct, reflect.Map:
		return "object"
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Float64:
		return "number"
	default:
		return t.Kind().String()
	}
}

// settles are the fields settle moves. Which sheet an entry is for, its name,
// its place, its cells and whatever deletes are never filled in for the caller.
var settles = map[string]bool{"formats": true, "widths": true, "merge": true, "charts": true, "freeze": true, "tab_color": true, "print": true}

// settle puts what stands beside sheets into the entry it belongs to: agents
// write formats there, and with one entry there is no doubt which sheet they
// mean. An empty list says nothing and is left out.
func settle(raw json.RawMessage) (json.RawMessage, error) {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return raw, nil // strict says what is wrong with it
	}
	var stray []string
	t := reflect.TypeFor[rawSheet]()
	for i := 0; i < t.NumField(); i++ {
		name := t.Field(i).Tag.Get("json")
		value, there := top[name]
		if !there || name == "delete" {
			continue
		}
		switch strings.Join(strings.Fields(string(value)), "") {
		case "null", "[]", "{}":
			delete(top, name)
		default:
			stray = append(stray, name)
		}
	}
	if len(stray) > 0 {
		var entries []map[string]json.RawMessage
		if json.Unmarshal(top["sheets"], &entries) != nil || len(entries) != 1 || entries[0] == nil {
			return nil, problem(stray[0], `it belongs into the entry of its sheet: {"sheets":[{"sheet":"Data",%q:…}]}`, stray[0])
		}
		for _, name := range stray {
			if !settles[name] || name == "charts" && deletes(top[name]) {
				return nil, problem(name, "it is not read here; give it in the entry of its sheet, in sheets")
			}
			for has := range entries[0] { // a field is read in any case
				if strings.EqualFold(has, name) {
					return nil, problem(name, "sheets[0] has it too; give it only there")
				}
			}
			entries[0][name] = top[name]
			delete(top, name)
		}
		list, err := json.Marshal(entries)
		if err != nil {
			return nil, err
		}
		top["sheets"] = list
	}
	return json.Marshal(top)
}

// deletes: one of the charts is to be deleted, or that can't be read.
func deletes(charts json.RawMessage) bool {
	var list []struct {
		Delete bool `json:"delete"`
	}
	if json.Unmarshal(charts, &list) != nil {
		return true
	}
	for _, c := range list {
		if c.Delete {
			return true
		}
	}
	return false
}

// Parse checks a request. formula says why a formula can't be written, or "".
func Parse(raw json.RawMessage, formula func(string) string) (Request, error) {
	raw, err := settle(raw)
	if err != nil {
		return Request{}, err
	}
	var in struct {
		Sheets []json.RawMessage `json:"sheets"`
	}
	if err := strict("", raw, &in); err != nil {
		return Request{}, err
	}
	if len(in.Sheets) == 0 || len(in.Sheets) > maxSheets {
		return Request{}, problem("sheets", "1 to %d entries are needed", maxSheets)
	}
	p := &parser{formula: formula}
	var out Request
	for i, raw := range in.Sheets {
		s, err := p.sheet(fmt.Sprintf("sheets[%d]", i), raw)
		if err != nil {
			return Request{}, err
		}
		out.sheets = append(out.sheets, s)
	}
	return out, nil
}

type parser struct {
	formula                 func(string) string
	cells, formatted, items int
}

func (p *parser) count(param string, n int) error {
	if p.items += n; p.items > maxItems {
		return problem(param, "one call takes at most %d formats, widths, merged areas and charts together; send the rest in a second call", maxItems)
	}
	return nil
}

// rawSheet is one entry of sheets as it is sent.
type rawSheet struct {
	Sheet    *string           `json:"sheet"`
	Name     *string           `json:"name"`
	Delete   bool              `json:"delete"`
	Position *int              `json:"position"`
	Hidden   *bool             `json:"hidden"`
	TabColor *string           `json:"tab_color"`
	Freeze   *string           `json:"freeze"`
	Cells    []json.RawMessage `json:"cells"`
	Formats  []json.RawMessage `json:"formats"`
	Widths   []json.RawMessage `json:"widths"`
	Merge    []string          `json:"merge"`
	Unmerge  []string          `json:"unmerge"`
	Charts   []json.RawMessage `json:"charts"`

	InsertRows    []json.RawMessage `json:"insert_rows"`
	InsertColumns []json.RawMessage `json:"insert_columns"`
	DeleteRows    []any             `json:"delete_rows"`
	DeleteColumns []any             `json:"delete_columns"`

	ConditionalFormats []json.RawMessage `json:"conditional_formats"`
	Validations        []json.RawMessage `json:"validations"`

	Sort   json.RawMessage `json:"sort"`
	Filter json.RawMessage `json:"filter"`

	Print json.RawMessage `json:"print"`
}

func (p *parser) sheet(at string, raw json.RawMessage) (sheetEntry, error) {
	var in rawSheet
	out := sheetEntry{param: at}
	if err := strict(at, raw, &in); err != nil {
		return out, err
	}
	if in.Sheet == nil && in.Name == nil {
		return out, problem(at+".name", "name is required for a new sheet; to change an existing sheet give its name in sheet")
	}
	if in.Sheet != nil {
		if out.from = *in.Sheet; out.from == "" {
			return out, problem(at+".sheet", "the name of an existing sheet is needed")
		}
		out.name = out.from
	}
	if in.Name != nil {
		out.name = *in.Name
		if why := badName(out.name); why != "" {
			return out, problem(at+".name", "%s", why)
		}
	}
	arrange, err := p.arrange(at, in)
	if err != nil {
		return out, err
	}
	out.arrange = arrange
	if out.print, err = p.print(at, in); err != nil {
		return out, err
	}
	if out.deleted = in.Delete; out.deleted {
		if in.Sheet == nil {
			return out, problem(at+".sheet", "name the existing sheet to delete")
		}
		if in.Name != nil || in.Position != nil || in.Hidden != nil || in.TabColor != nil || in.Freeze != nil ||
			len(in.Cells)+len(in.Formats)+len(in.Widths)+len(in.Merge)+len(in.Unmerge)+len(in.Charts)+len(in.InsertRows)+len(in.InsertColumns)+len(in.DeleteRows)+len(in.DeleteColumns)+len(in.ConditionalFormats)+len(in.Validations) > 0 {
			return out, problem(at+".delete", "a deleted sheet takes no other change")
		}
		return out, nil
	}
	if in.Position != nil {
		if out.place = *in.Position; out.place < 1 {
			return out, problem(at+".position", "1 is the first place")
		}
	}
	out.hidden = in.Hidden
	if in.TabColor != nil {
		if out.tab, err = color(at+".tab_color", *in.TabColor); err != nil {
			return out, err
		}
	}
	if in.Freeze != nil {
		a, ok := sheetproof.ParseArea(strings.ToUpper(*in.Freeze))
		if !ok || a.Col1 != a.Col2 || a.Row1 != a.Row2 || a.Col1 > maxCols || a.Row1 > maxRows {
			return out, problem(at+".freeze", "one cell is needed: the first one that scrolls, such as A2")
		}
		out.freeze = &sheetproof.Freeze{Rows: a.Row1 - 1, Cols: a.Col1 - 1}
	}
	if out.lines, err = p.lines(at, in); err != nil {
		return out, err
	}
	if out.rules, err = p.rules(at, in); err != nil {
		return out, err
	}
	if len(out.lines) > 0 && in.Sheet == nil {
		return out, problem(out.lines[0].param, "a new sheet has nothing to move; write its cells where they belong")
	}
	for i, raw := range in.Cells {
		b, err := p.block(fmt.Sprintf("%s.cells[%d]", at, i), raw)
		if err != nil {
			return out, err
		}
		out.cells = append(out.cells, b)
	}
	for i, raw := range in.Formats {
		f, err := p.format(fmt.Sprintf("%s.formats[%d]", at, i), raw)
		if err != nil {
			return out, err
		}
		out.formats = append(out.formats, f)
	}
	for i, raw := range in.Widths {
		w, err := width(fmt.Sprintf("%s.widths[%d]", at, i), raw)
		if err != nil {
			return out, err
		}
		out.widths = append(out.widths, w)
	}
	for _, m := range []struct {
		name string
		in   []string
		out  *[]sheetproof.Area
	}{{"merge", in.Merge, &out.merge}, {"unmerge", in.Unmerge, &out.unmerge}} {
		for i, s := range m.in {
			param := fmt.Sprintf("%s.%s[%d]", at, m.name, i)
			a, err := p.area(param, s)
			if err != nil {
				return out, err
			}
			if a.Col1 == a.Col2 && a.Row1 == a.Row2 {
				return out, problem(param, "more than one cell is needed, such as A1:C1")
			}
			*m.out = append(*m.out, a)
		}
	}
	for i, raw := range in.Charts {
		c, err := p.chart(fmt.Sprintf("%s.charts[%d]", at, i), raw, out.name)
		if err != nil {
			return out, err
		}
		out.charts = append(out.charts, c)
	}
	return out, p.count(at, len(in.Formats)+len(in.Widths)+len(in.Merge)+len(in.Unmerge)+len(in.Charts))
}

// badName: the rules of a sheet's name.
func badName(s string) string {
	switch {
	case s == "":
		return "name is required"
	case !utf8.ValidString(s) || len(utf16.Encode([]rune(s))) > maxName:
		return fmt.Sprintf("a sheet's name has at most %d characters", maxName)
	case strings.ContainsAny(s, `[]:*?/\`):
		return `a sheet's name can't hold any of []:*?/\`
	case strings.HasPrefix(s, "'") || strings.HasSuffix(s, "'"):
		return "a sheet's name can't begin or end with '"
	case strings.TrimSpace(s) != s || strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return "a sheet's name can't begin or end with a blank or hold control characters"
	case strings.EqualFold(s, "History"):
		return "Excel keeps this name for itself"
	}
	return ""
}

func (p *parser) area(param, s string) (sheetproof.Area, error) {
	a, ok := sheetproof.ParseArea(strings.ReplaceAll(strings.ToUpper(s), "$", ""))
	if !ok {
		return a, problem(param, "an area of this sheet is needed, such as A1:C5; whole rows and columns are not taken")
	}
	if a.Row2-a.Row1 >= maxRows || a.Col2-a.Col1 >= maxCols {
		return a, problem(param, "an area has at most %d rows and %d columns", maxRows, maxCols)
	}
	return a, nil
}

func (p *parser) block(at string, raw json.RawMessage) (cellBlock, error) {
	var in struct {
		At     string  `json:"at"`
		Values [][]any `json:"values"`
	}
	out := cellBlock{param: at}
	if err := strict(at, raw, &in); err != nil {
		return out, err
	}
	first, ok := sheetproof.ParseArea(strings.ToUpper(in.At))
	if !ok || first.Col1 != first.Col2 || first.Row1 != first.Row2 {
		return out, problem(at+".at", "one cell is needed, such as A1")
	}
	out.col, out.row = first.Col1, first.Row1
	if len(in.Values) == 0 || len(in.Values) > maxRows {
		return out, problem(at+".values", "1 to %d rows are needed", maxRows)
	}
	for i, row := range in.Values {
		if len(row) > maxCols || out.col+len(row)-1 > 16384 || out.row+i > 1048576 {
			return out, problem(fmt.Sprintf("%s.values[%d]", at, i), "a row has at most %d values", maxCols)
		}
		if p.cells += len(row); p.cells > maxCells {
			return out, problem(at+".values", "one call writes at most %d cells; send the rest in a second call", maxCells)
		}
		for j, v := range row {
			got, why := p.value(v)
			if why != "" {
				return out, problem(fmt.Sprintf("%s.values[%d][%d]", at, i, j), "%s", why)
			}
			row[j] = got
		}
	}
	out.values = in.Values
	return out, nil
}

func (p *parser) value(v any) (any, string) {
	switch v := v.(type) {
	case nil, bool:
		return v, ""
	case json.Number:
		n, why := exactNumber(string(v))
		if why != "" {
			return nil, why
		}
		return n, ""
	case string:
		if v == "" {
			return nil, ""
		}
		if !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool {
			return r < 0x20 && r != '\n' && r != '\t' || r == 0x7f || r >= 0xfffe && r <= 0xffff
		}) {
			return nil, "this text holds control characters"
		}
		if len(utf16.Encode([]rune(v))) > maxText {
			return nil, fmt.Sprintf("a cell holds at most %d characters", maxText)
		}
		if !strings.HasPrefix(v, "=") {
			return v, ""
		}
		if why := p.formula(v); why != "" {
			return nil, why
		}
		if _, ok := sheetproof.SheetNames(v[1:]); !ok {
			return nil, "this formula can't be read"
		}
		if why := exactFormula(v[1:]); why != "" {
			return nil, why
		}
		return sheetproof.Formula(v[1:]), ""
	default:
		return nil, "a number, text, true, false or null is needed"
	}
}

func color(param, s string) (*string, error) {
	hex, ok := strings.CutPrefix(s, "#")
	if !ok || len(hex) != 6 || strings.Trim(hex, "0123456789abcdefABCDEF") != "" {
		return nil, problem(param, "a colour is written #RRGGBB, such as #1F4E79")
	}
	hex = strings.ToUpper(hex)
	return &hex, nil
}

func oneOf(param, s string, of ...string) (*string, error) {
	for _, x := range of {
		if s == x {
			return &x, nil
		}
	}
	return nil, problem(param, "it is one of %s", strings.Join(of, ", "))
}

func (p *parser) format(at string, raw json.RawMessage) (formatEntry, error) {
	var in struct {
		Range       string   `json:"range"`
		Number      *string  `json:"number"`
		Bold        *bool    `json:"bold"`
		Italic      *bool    `json:"italic"`
		Underline   *bool    `json:"underline"`
		Color       *string  `json:"color"`
		Fill        *string  `json:"fill"`
		Font        *string  `json:"font"`
		Size        *float64 `json:"size"`
		Align       *string  `json:"align"`
		VAlign      *string  `json:"valign"`
		Wrap        *bool    `json:"wrap"`
		Border      *string  `json:"border"`
		BorderStyle *string  `json:"border_style"`
		BorderColor *string  `json:"border_color"`
	}
	out := formatEntry{param: at}
	err := strict(at, raw, &in)
	if err != nil {
		return out, err
	}
	if out.Area, err = p.area(at+".range", in.Range); err != nil {
		return out, err
	}
	if p.formatted += (out.Col2 - out.Col1 + 1) * (out.Row2 - out.Row1 + 1); p.formatted > maxFormatted {
		return out, problem(at+".range", "one call formats at most %d cells", maxFormatted)
	}
	if in.Number != nil {
		if *in.Number == "" || len(*in.Number) > 255 || !utf8.ValidString(*in.Number) || strings.ContainsFunc(*in.Number, func(r rune) bool { return r < 0x20 }) {
			return out, problem(at+".number", "a number format is needed, such as #,##0.00; General is the plain one")
		}
		out.Number = in.Number
	}
	out.Bold, out.Italic, out.Underline, out.Wrap = in.Bold, in.Italic, in.Underline, in.Wrap
	if in.Color != nil {
		if out.Color, err = color(at+".color", *in.Color); err != nil {
			return out, err
		}
	}
	if in.Fill != nil {
		none := ""
		if out.Fill = &none; *in.Fill != "none" {
			if out.Fill, err = color(at+".fill", *in.Fill); err != nil {
				return out, err
			}
		}
	}
	if in.Font != nil {
		if *in.Font == "" || len(*in.Font) > maxName || strings.ContainsFunc(*in.Font, func(r rune) bool { return r < 0x20 || strings.ContainsRune(`<>&"`, r) }) {
			return out, problem(at+".font", "the name of a font is needed, such as Arial")
		}
		out.FontName = in.Font
	}
	if in.Size != nil {
		if *in.Size < 1 || *in.Size > 409 || *in.Size*2 != math.Trunc(*in.Size*2) {
			return out, problem(at+".size", "a size is 1 to 409, in halves")
		}
		out.Size = in.Size
	}
	if in.Align != nil {
		if out.Horizontal, err = oneOf(at+".align", *in.Align, "left", "center", "right"); err != nil {
			return out, err
		}
	}
	if in.VAlign != nil {
		if out.Vertical, err = oneOf(at+".valign", *in.VAlign, "top", "center", "bottom"); err != nil {
			return out, err
		}
	}
	if in.Border == nil && (in.BorderStyle != nil || in.BorderColor != nil) {
		return out, problem(at+".border", "say which edges: all, outside, top or bottom")
	}
	if in.Border != nil {
		b := sheetproof.Border{Style: "thin", Color: "000000"}
		edges, err := oneOf(at+".border", *in.Border, "all", "outside", "top", "bottom")
		if err != nil {
			return out, err
		}
		b.Edges = *edges
		if in.BorderStyle != nil {
			style, err := oneOf(at+".border_style", *in.BorderStyle, "thin", "medium", "thick", "dashed", "dotted", "double")
			if err != nil {
				return out, err
			}
			b.Style = *style
		}
		if in.BorderColor != nil {
			c, err := color(at+".border_color", *in.BorderColor)
			if err != nil {
				return out, err
			}
			b.Color = *c
		}
		out.Border = &b
	}
	if out.Format == (sheetproof.Format{Area: out.Area}) {
		return out, problem(at, "it changes nothing; give at least one of number, bold, color, fill, align, border and the others")
	}
	return out, nil
}

func width(at string, raw json.RawMessage) (sheetproof.Width, error) {
	var in struct {
		Columns string  `json:"columns"`
		Chars   float64 `json:"chars"`
	}
	if err := strict(at, raw, &in); err != nil {
		return sheetproof.Width{}, err
	}
	from, to, two := strings.Cut(strings.ToUpper(in.Columns), ":")
	if !two {
		to = from
	}
	a, ok := sheetproof.ParseArea(from + "1:" + to + "1")
	if !ok || a.Col2-a.Col1 >= maxCols {
		return sheetproof.Width{}, problem(at+".columns", "columns are written B or B:D")
	}
	if in.Chars < 1 || in.Chars > 250 {
		return sheetproof.Width{}, problem(at+".chars", "a width is 1 to 250 characters")
	}
	return sheetproof.Width{First: a.Col1, Last: a.Col2, Chars: in.Chars}, nil
}

// address reads an address that can name its sheet.
func address(s, sheet string) (string, string, bool) {
	i := strings.LastIndexByte(s, '!')
	if i < 0 {
		return sheet, s, true
	}
	sheet, s = s[:i], s[i+1:]
	if strings.HasPrefix(sheet, "'") {
		if len(sheet) < 3 || !strings.HasSuffix(sheet, "'") {
			return "", "", false
		}
		sheet = strings.ReplaceAll(sheet[1:len(sheet)-1], "''", "'")
	}
	return sheet, s, sheet != ""
}

func (p *parser) chart(at string, raw json.RawMessage, sheet string) (chartEntry, error) {
	var in struct {
		Chart  *int    `json:"chart"`
		Type   *string `json:"type"`
		Title  *string `json:"title"`
		Data   *string `json:"data"`
		At     *string `json:"at"`
		MoveTo *string `json:"move_to"`
		Delete bool    `json:"delete"`
	}
	out, entry := chartEntry{param: at}, sheet
	err := strict(at, raw, &in)
	if err != nil {
		return out, err
	}
	if in.Title != nil {
		if len([]rune(*in.Title)) > maxTitle || !utf8.ValidString(*in.Title) || strings.ContainsFunc(*in.Title, func(r rune) bool { return r < 0x20 }) {
			return out, problem(at+".title", "a title is one line of at most %d characters", maxTitle)
		}
		out.title = in.Title
	}
	if in.At != nil {
		if in.MoveTo != nil {
			sheet = *in.MoveTo
		}
		on, cell, ok := address(*in.At, sheet)
		a, read := sheetproof.ParseArea(strings.ReplaceAll(strings.ToUpper(cell), "$", ""))
		if !ok || !read || a.Col1 != a.Col2 || a.Row1 != a.Row2 {
			return out, problem(at+".at", "one cell is needed, such as E2")
		}
		if on != sheet {
			return out, problem(at+".at", "it is a cell of this entry's sheet, %q; to place a chart on %q put it into the charts of that sheet's entry", sheet, on)
		}
		out.at = &a
	}
	if in.Chart == nil {
		switch {
		case in.Delete || in.MoveTo != nil:
			return out, problem(at+".chart", "say which chart: 1 is the first chart of this sheet")
		case in.Type == nil:
			return out, problem(at+".type", "type is required for a new chart: column, bar, line, pie, doughnut or area")
		case in.Title == nil:
			return out, problem(at+".title", "title is required for a new chart; an empty one shows none")
		case in.Data == nil:
			return out, problem(at+".data", "data is required for a new chart, such as 'Data'!A1:B5")
		case in.At == nil:
			return out, problem(at+".at", "at is required for a new chart, such as E2")
		}
		kind, err := oneOf(at+".type", *in.Type, "column", "bar", "line", "pie", "doughnut", "area")
		if err != nil {
			return out, err
		}
		out.kind = *kind
		return out, p.chartData(at, *in.Data, sheet, &out)
	}
	if out.number = *in.Chart; out.number < 1 {
		return out, problem(at+".chart", "1 is the first chart of this sheet")
	}
	if in.Type != nil {
		kind, err := oneOf(at+".type", *in.Type, chartTypes...)
		if err != nil {
			return out, err
		}
		out.kind = *kind
	}
	if out.delete = in.Delete; out.delete {
		if in.Type != nil || in.Title != nil || in.At != nil || in.MoveTo != nil || in.Data != nil {
			return out, problem(at+".delete", "a deleted chart takes no other change")
		}
		return out, nil
	}
	if in.MoveTo != nil {
		if out.moveTo = *in.MoveTo; out.moveTo == "" || in.At == nil {
			return out, problem(at+".at", "say where on the other sheet the chart goes, such as E2")
		}
	}
	if in.Type == nil && in.Title == nil && in.At == nil && in.Data == nil {
		return out, problem(at, "it changes nothing; give type, data, title, at, move_to or delete")
	}
	if in.Data != nil {
		return out, p.chartData(at, *in.Data, entry, &out)
	}
	return out, nil
}

// chartData reads the cells a chart shows, on entry's sheet when none is named.
func (p *parser) chartData(at, data, entry string, out *chartEntry) error {
	at += ".data"
	pieces, ok := split(data)
	if !ok || len(pieces) > maxCols {
		return problem(at, "an area is needed, such as 'Data'!A1:B5, or areas of one sheet such as A1:A6,D1:D6")
	}
	var areas []sheetproof.Area
	for i, piece := range pieces {
		on, area, ok := address(piece, entry)
		if !ok || i > 0 && !strings.EqualFold(on, out.sheet) {
			return problem(at, "an area is needed, such as 'Data'!A1:B5, or areas of one sheet such as A1:A6,D1:D6")
		}
		if i == 0 {
			out.sheet, entry = on, on
		}
		a, err := p.area(at, area)
		if err != nil {
			return err
		}
		areas = append(areas, a)
	}
	// Areas beside each other are columns of one table, areas under each other
	// its rows: the first holds the labels, or the names.
	first := areas[0]
	all := first
	for _, a := range areas[1:] {
		out.across = first.Col1 == a.Col1 && first.Col2 == a.Col2
		from, to := all.Col2+1, a.Col1
		if out.across {
			from, to = all.Row2+1, a.Row1
		}
		if !out.across && (first.Row1 != a.Row1 || first.Row2 != a.Row2) || to < from {
			return problem(at, "the areas must be columns of the same rows, or rows of the same columns, from the first to the last: A1:A6,D1:D6")
		}
		for n := from; n < to; n++ {
			out.skip = append(out.skip, n)
		}
		all.Col2, all.Row2 = max(all.Col2, a.Col2), max(all.Row2, a.Row2)
	}
	if all.Row1 == all.Row2 || all.Col1 == all.Col2 {
		return problem(at, "the labels and at least one row or column of values are needed, such as A1:B5")
	}
	if _, err := p.area(at, all.String()); err != nil {
		return err
	}
	out.data = all
	return nil
}

// split cuts a list of areas at its commas; a sheet's name in quotes may hold one.
func split(s string) ([]string, bool) {
	var out []string
	quoted, from := false, 0
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\'':
			quoted = !quoted
		case s[i] == ',' && !quoted:
			out, from = append(out, strings.TrimSpace(s[from:i])), i+1
		}
	}
	return append(out, strings.TrimSpace(s[from:])), !quoted
}

func quote(names []string) string {
	out := make([]string, 0, len(names))
	for i, n := range names {
		if i == 20 {
			out = append(out, fmt.Sprintf("and %d more", len(names)-20))
			break
		}
		out = append(out, strconv.Quote(n))
	}
	return strings.Join(out, ", ")
}
