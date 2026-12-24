package pdfcraft

import (
	"context"
	"encoding/json"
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
		Fields []struct {
			Name  string `json:"name"`
			Type  string `json:"type"`
			Value any    `json:"value"`
		} `json:"fields"`
	}
	if json.Unmarshal(raw, &read) != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	values, _ := params["values"].(map[string]any)
	out := formStored{Checked: "The form fields in the saved file were compared with the request.", Filled: len(values)}
	var wrong []string
	for _, name := range sortedNames(values) {
		match := formDiffers
		for _, f := range read.Fields {
			if f.Name == name {
				match = max(match, compareField(values[name], f.Value, f.Type))
			}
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

func compareField(want, got any, kind string) int {
	list := func(v any) []string {
		switch v := v.(type) {
		case nil:
			return nil
		case string:
			if v == "" {
				return nil
			}
			return []string{strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(v)}
		case []any:
			var out []string
			for _, x := range v {
				s, _ := x.(string)
				out = append(out, s)
			}
			return out
		}
		raw, _ := json.Marshal(v)
		return []string{string(raw)}
	}
	_, widget := want.(map[string]any) // {"widget": n} names a button, not its option
	w, g := list(want), list(got)
	switch {
	case !widget && strings.Join(w, "\x00") == strings.Join(g, "\x00"):
		return formSame
	case widget && len(g) != 0 && g[0] != "false":
		return formSame
	case kind != "text" && kind != "checkbox" && len(w) != 0 && len(g) != 0:
		return formOtherName
	}
	return formDiffers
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
