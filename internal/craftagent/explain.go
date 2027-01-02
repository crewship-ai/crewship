package craftagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	// maxNamedTools bounds the names an unknown_tool refusal lists.
	maxNamedTools = 100
	// maxProblems bounds what one invalid_params refusal says is wrong.
	maxProblems = 5
	maxDepth    = 8
)

// unknownTool refuses a tool the document does not have and names those it
// has. An agent often calls a tool as the application itself or another
// document names it.
func (c Catalog) unknownTool(name string) *Refusal {
	names := make([]string, 0, len(c.Tools))
	instead := ""
	for _, t := range c.Tools {
		names = append(names, t.Name)
		if instead == "" && name != "" && t.Upstream == name {
			instead = t.Name
		}
	}
	detail := map[string]any{"tools": names}
	if len(names) > maxNamedTools {
		detail["tools"], detail["more"] = names[:maxNamedTools], len(names)-maxNamedTools
	}
	r := Refuse(ReasonUnknownTool, detail)
	r.Hint = "Call one of detail.tools by exactly that name. craft_tools with tool gives its schema."
	if instead != "" {
		r.Hint = "Call " + instead + ". " + r.Hint
	}
	return r
}

// schemaPart is what of a tool's schema a refusal can explain.
type schemaPart struct {
	Type       any                        `json:"type"`
	Required   []string                   `json:"required"`
	Properties map[string]json.RawMessage `json:"properties"`
	Additional json.RawMessage            `json:"additionalProperties"`
	Items      json.RawMessage            `json:"items"`
	Enum       []any                      `json:"enum"`
	Minimum    *float64                   `json:"minimum"`
	Maximum    *float64                   `json:"maximum"`
	MinLength  int                        `json:"minLength"`
	MinItems   int                        `json:"minItems"`
	MaxItems   *int                       `json:"maxItems"`
}

// paramProblem says in words what of params does not fit the tool's schema:
// what is missing, what the tool does not have, and what is of another kind.
// It names parameters and never repeats a value.
func paramProblem(schema, params json.RawMessage) string {
	var v any
	if len(bytes.TrimSpace(params)) == 0 {
		params = json.RawMessage(`{}`)
	}
	if json.Unmarshal(params, &v) != nil {
		return "params must be a JSON object"
	}
	var out []string
	explain(schema, v, "", 0, &out)
	if len(out) > maxProblems {
		out = append(out[:maxProblems], "and more")
	}
	if len(out) == 0 {
		return "a value is not one this tool can use; compare each with input_schema"
	}
	return strings.Join(out, "; ")
}

func explain(schema json.RawMessage, v any, at string, depth int, out *[]string) {
	var s schemaPart
	if depth > maxDepth || len(*out) > maxProblems || json.Unmarshal(schema, &s) != nil {
		return
	}
	say := func(format string, args ...any) {
		where := at
		if where == "" {
			where = "params"
		}
		*out = append(*out, where+" "+fmt.Sprintf(format, args...))
	}
	if want := kinds(s.Type); len(want) != 0 && !slices.ContainsFunc(want, func(k string) bool { return isKind(v, k) }) {
		say("must be of type %s", strings.Join(want, " or "))
		return
	}
	if len(s.Enum) != 0 && !slices.ContainsFunc(s.Enum, func(e any) bool { return fmt.Sprint(e) == fmt.Sprint(v) }) {
		names := make([]string, len(s.Enum))
		for i, e := range s.Enum {
			names[i] = fmt.Sprint(e)
		}
		say("must be one of: %s", short(strings.Join(names, ", "), 300))
	}
	switch v := v.(type) {
	case float64:
		if s.Minimum != nil && v < *s.Minimum {
			say("must be at least %v", *s.Minimum)
		}
		if s.Maximum != nil && v > *s.Maximum {
			say("must be at most %v", *s.Maximum)
		}
	case string:
		if len([]rune(v)) < s.MinLength {
			say("must have at least %d characters", s.MinLength)
		}
	case []any:
		if len(v) < s.MinItems {
			say("must have at least %d items", s.MinItems)
		}
		if s.MaxItems != nil && len(v) > *s.MaxItems {
			say("must have at most %d items", *s.MaxItems)
		}
		if len(s.Items) != 0 {
			for i, x := range v {
				explain(s.Items, x, fmt.Sprintf("%s[%d]", at, i), depth+1, out)
			}
		}
	case map[string]any:
		path := func(k string) string {
			k = short(k, 80)
			if at == "" {
				return k
			}
			return at + "." + k
		}
		for _, k := range s.Required {
			if _, ok := v[k]; !ok {
				*out = append(*out, path(k)+" is missing")
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if part, ok := s.Properties[k]; ok {
				explain(part, v[k], path(k), depth+1, out)
			} else if string(s.Additional) == "false" {
				*out = append(*out, path(k)+" is not a parameter here; there are: "+short(strings.Join(slices.Sorted(maps.Keys(s.Properties)), ", "), 300))
			}
		}
	}
}

// kinds are the types a schema allows; none when it does not say.
func kinds(t any) []string {
	switch t := t.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, k := range t {
			if k, ok := k.(string); ok {
				out = append(out, k)
			}
		}
		return out
	}
	return nil
}

func isKind(v any, kind string) bool {
	switch v := v.(type) {
	case nil:
		return kind == "null"
	case bool:
		return kind == "boolean"
	case string:
		return kind == "string"
	case float64:
		return kind == "number" || kind == "integer" && v == float64(int64(v))
	case []any:
		return kind == "array"
	case map[string]any:
		return kind == "object"
	}
	return false
}

func short(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit], "") + "…"
}
