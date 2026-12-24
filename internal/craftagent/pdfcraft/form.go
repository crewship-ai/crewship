package pdfcraft

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// The most one form_fill takes: a whole form in one call.
const (
	maxFormFields     = 300
	maxFormValueRunes = 10000
)

// checkFormValues bounds form_fill before the engine runs.
func checkFormValues(params map[string]any) error {
	values, ok := params["values"].(map[string]any)
	why := ""
	switch {
	case !ok || len(values) == 0:
		why = "values maps field names, as form_fields lists them, to their values"
	case len(values) > maxFormFields:
		why = "at most " + strconv.Itoa(maxFormFields) + " fields in one call"
	}
	for _, name := range sortedNames(values) {
		if s, ok := values[name].(string); ok && utf8.RuneCountInString(s) > maxFormValueRunes {
			why = "at most " + strconv.Itoa(maxFormValueRunes) + " characters in one value: " + shortName(name)
		}
	}
	if why != "" {
		return craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"argument": "values", "why": why})
	}
	return nil
}

// formStored is Candidate.Stored of form_fill. The values stay out: it is kept
// with the request, and a form holds personal data.
type formStored struct {
	Checked string   `json:"checked"`
	Filled  int      `json:"filled"`
	Fields  []string `json:"fields"`
	// OtherName: fields whose chosen option the form keeps under another name.
	OtherName []string `json:"other_name,omitempty"`
}

// checkForm reads the fields back from the file to be saved and compares them
// with the request. Nothing is saved when one of them differs.
func (a *Adapter) checkForm(ctx context.Context, doc craftagent.Document, params map[string]any, file []byte) (json.RawMessage, error) {
	raw, err := a.Read(ctx, doc, craftagent.Call{Tool: "form_fields"}, file)
	if err != nil {
		return nil, err
	}
	var read struct {
		Fields []formField `json:"fields"`
	}
	if json.Unmarshal(raw, &read) != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	values, _ := params["values"].(map[string]any)
	out := formStored{Checked: "The form fields in the saved file were compared with the request.", Filled: len(values)}
	var wrong []string
	for _, name := range sortedNames(values) {
		match := formDiffers
		// The engine takes the first field of a name.
		if i := slices.IndexFunc(read.Fields, func(f formField) bool { return f.Name == name }); i >= 0 {
			match = read.Fields[i].holds(values[name])
		}
		switch match {
		case formDiffers:
			wrong = append(wrong, shortName(name))
		case formOtherName:
			out.OtherName = append(out.OtherName, shortName(name))
		}
		out.Fields = append(out.Fields, shortName(name))
	}
	if len(wrong) != 0 {
		r := craftagent.Refuse(craftagent.ReasonLostFidelity, map[string]any{"fields": wrong[:min(len(wrong), 20)], "count": len(wrong)})
		r.Message = "These fields would not hold the value you sent, so nothing was saved."
		r.Hint = "Read form_fields: a field may take fewer characters or other options. Send a value it takes, or tell the person."
		r.Retry = craftagent.RetryFix
		return nil, r
	}
	if len(out.Fields) > 50 {
		out.Fields = out.Fields[:50]
	}
	return json.Marshal(out)
}

const (
	formDiffers = iota
	formOtherName
	formSame
)

// formField is a field as form_fields lists it.
type formField struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value any    `json:"value"`
	// ExportValues names each button of a check box or radio group, in order.
	ExportValues []*string `json:"export_values"`
	// OnWidgets are the radio buttons that are on, from 1.
	OnWidgets []int `json:"on_widgets"`
	// Options are {value, label} of a list, or the names that tick one of a
	// check box's different buttons; Checked is the one ticked.
	Options  []json.RawMessage `json:"options"`
	Checked  *string           `json:"checked"`
	Selected []int             `json:"selected"` // options of a list, from 1
}

type formOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// holds says whether the saved field provably holds want, read as the engine
// reads it (value_for in PDFCraft's form_fill). A field that holds something
// else, such as what it held before, differs.
func (f formField) holds(want any) int {
	is := func(ok bool) int {
		if ok {
			return formSame
		}
		return formDiffers
	}
	switch f.Type {
	case "checkbox":
		return is(f.ticked(want))
	case "radio":
		return is(f.chosen(want))
	case "combo", "list":
		return f.picked(want)
	}
	text, ok := formText(want)
	got, isText := f.Value.(string)
	return is(ok && (isText || f.Value == nil) && formLines(text) == formLines(got))
}

func formLines(s string) string { return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s) }

// formText is a single value as text; no value is an empty one.
func formText(v any) (string, bool) {
	switch v := v.(type) {
	case nil:
		return "", true
	case string:
		return v, true
	case float64, json.Number, bool:
		raw, err := json.Marshal(v)
		return string(raw), err == nil
	}
	return "", false
}

// formWidget is n of {"widget": n}, which names one button.
func formWidget(want any) (n int, ok bool) {
	m, ok := want.(map[string]any)
	if !ok {
		return 0, false
	}
	text, _ := formText(m["widget"])
	n, err := strconv.Atoi(text)
	return n, err == nil
}

// button is the name of button n.
func (f formField) button(n int) (string, bool) {
	if n < 1 || n > len(f.ExportValues) || f.ExportValues[n-1] == nil {
		return "", false
	}
	return *f.ExportValues[n-1], true
}

func (f formField) ticked(want any) bool {
	on, ok := f.Value.(bool)
	if !ok {
		return false
	}
	// Options are there only when the buttons differ: then Checked says which
	// one is ticked. Without them all buttons are ticked together.
	var names []string
	for _, raw := range f.Options {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return false
		}
		names = append(names, s)
	}
	ticked := func(name string) bool { return on && f.Checked != nil && *f.Checked == name }
	if n, ok := formWidget(want); ok {
		name, known := f.button(n)
		if !known || len(names) == 0 {
			return known && on
		}
		// The names are those of the buttons only when both lists agree.
		var buttons []string
		for i := range f.ExportValues {
			if b, ok := f.button(i + 1); ok && !slices.Contains(buttons, b) {
				buttons = append(buttons, b)
			}
		}
		return slices.Equal(buttons, names) && ticked(name)
	}
	if b, ok := want.(bool); ok {
		return on == b
	}
	text, ok := want.(string)
	if !ok {
		return false
	}
	text = strings.TrimSpace(text)
	if len(names) != 0 {
		return slices.Contains(names, text) && ticked(text) || !on && formOff(text)
	}
	for i := range f.ExportValues {
		if b, ok := f.button(i + 1); ok && b == text {
			return on
		}
	}
	if formOff(text) {
		return !on
	}
	return on && slices.Contains([]string{"yes", "true", "on", "1", "x", "checked"}, strings.ToLower(text))
}

func formOff(text string) bool {
	return slices.Contains([]string{"", "no", "false", "off", "0", "unchecked"}, strings.ToLower(text))
}

func (f formField) chosen(want any) bool {
	if text, ok := formText(want); ok && (want == nil || want == false || text == "") {
		return f.Value == nil && len(f.OnWidgets) == 0
	}
	stored, ok := f.Value.(string)
	if !ok || len(f.OnWidgets) == 0 {
		return false
	}
	// Buttons that are on together have one name.
	name, ok := f.button(f.OnWidgets[0])
	for _, n := range f.OnWidgets {
		if other, known := f.button(n); !known || other != name {
			ok = false
		}
	}
	if !ok || stored != name {
		return false
	}
	if n, ok := formWidget(want); ok {
		return slices.Contains(f.OnWidgets, n)
	}
	switch want := want.(type) {
	case string:
		return want == name
	case float64:
		got, err := strconv.ParseFloat(strings.TrimSpace(name), 64)
		return err == nil && got == want
	}
	return false
}

// picked compares a list's choices. Each is an option's value, or its label,
// for which the form keeps the value.
func (f formField) picked(want any) int {
	values := func(v any) ([]string, bool) {
		if many, ok := v.([]any); ok {
			var out []string
			for _, x := range many {
				s, ok := x.(string)
				if !ok {
					return nil, false
				}
				out = append(out, s)
			}
			return out, true
		}
		s, ok := formText(v)
		if s == "" {
			return nil, ok
		}
		return []string{s}, ok
	}
	w, ok := values(want)
	g, known := values(f.Value)
	if !ok || !known {
		return formDiffers
	}
	options := make([]formOption, len(f.Options))
	for i, raw := range f.Options {
		if json.Unmarshal(raw, &options[i]) != nil {
			return formDiffers
		}
	}
	match, renamed := map[string]int{}, false
	for _, s := range w {
		at := slices.IndexFunc(options, func(o formOption) bool { return o.Value == s })
		if at < 0 {
			at = slices.IndexFunc(options, func(o formOption) bool { return o.Label == s })
		}
		if at < 0 {
			match[s] = 1 // the person's own text, where the field takes it
			continue
		}
		value := options[at].Value
		if value != s {
			renamed = true
			// Options that share a value differ only by which one is selected.
			if !slices.Contains(f.Selected, at+1) {
				return formDiffers
			}
		}
		match[value] = 1
	}
	for _, s := range g {
		if match[s] == 0 {
			return formDiffers
		}
		match[s]++
	}
	for _, n := range match {
		if n < 2 {
			return formDiffers
		}
	}
	if renamed {
		return formOtherName
	}
	return formSame
}

func sortedNames(values map[string]any) []string {
	names := make([]string, 0, len(values))
	for n := range values {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func shortName(name string) string {
	if r := []rune(name); len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return name
}
