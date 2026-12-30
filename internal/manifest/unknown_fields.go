package manifest

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	yamlUnmarshaler = reflect.TypeFor[yaml.Unmarshaler]()
	yamlNodeType    = reflect.TypeFor[yaml.Node]()
	// Reads its own YAML, but as the plain struct it is.
	composioGrantType = reflect.TypeFor[ComposioToolkitGrant]()
)

// decodeDocument decodes one manifest document and refuses fields the target
// type does not have. yaml.Node.Decode has no strict mode of its own, and
// Decoder.KnownFields does not reach it.
//
// A type with an inline map (the routine spec and its steps) accepts any key by
// design; routinePlanWarnings names the ones the routine DSL does not know.
func decodeDocument(raw *yaml.Node, number int, kind string, out any) error {
	var problems []string
	collectUnknownFields(raw, reflect.TypeOf(out), "", &problems)
	if len(problems) == 0 {
		return raw.Decode(out)
	}
	var head struct {
		Metadata struct {
			Slug string `yaml:"slug"`
			Name string `yaml:"name"`
		} `yaml:"metadata"`
	}
	_ = raw.Decode(&head)
	label := kind
	if name := head.Metadata.Slug; name != "" {
		label += fmt.Sprintf(" %q", name)
	} else if name := head.Metadata.Name; name != "" {
		label += fmt.Sprintf(" %q", name)
	}
	for i := range problems {
		problems[i] = fmt.Sprintf("document %d (%s), %s", number, label, problems[i])
	}
	return errors.New(strings.Join(problems, "\n"))
}

func collectUnknownFields(n *yaml.Node, t reflect.Type, path string, problems *[]string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == yamlNodeType || (t != composioGrantType && reflect.PointerTo(t).Implements(yamlUnmarshaler)) {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, child := range n.Content {
			collectUnknownFields(child, t, path, problems)
		}
	case yaml.SequenceNode:
		if t.Kind() != reflect.Slice && t.Kind() != reflect.Array {
			return
		}
		for i, child := range n.Content {
			collectUnknownFields(child, t.Elem(), fmt.Sprintf("%s[%d]", path, i), problems)
		}
	case yaml.MappingNode:
		var fields map[string]reflect.Type
		open := false
		switch t.Kind() {
		case reflect.Struct:
			fields = map[string]reflect.Type{}
			open = yamlFields(t, fields)
		case reflect.Map:
		default:
			return
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			child := key.Value
			if path != "" {
				child = path + "." + key.Value
			}
			if t.Kind() == reflect.Map {
				collectUnknownFields(value, t.Elem(), child, problems)
				continue
			}
			if key.ShortTag() == "!!merge" {
				// An aliased mapping is reported where its anchor is written
				// if that place has the same type; here only inline ones are.
				collectUnknownFields(value, t, path, problems)
				continue
			}
			if field, ok := fields[key.Value]; ok {
				collectUnknownFields(value, field, child, problems)
			} else if !open {
				problem := fmt.Sprintf("line %d: unknown field %q", key.Line, child)
				if near := nearestField(key.Value, fields); near != "" {
					problem += fmt.Sprintf(" (did you mean %q?)", near)
				}
				*problems = append(*problems, problem)
			}
		}
	}
}

// yamlFields lists the keys yaml.v3 accepts for a struct. It reports true when
// an inline map takes every other key.
func yamlFields(t reflect.Type, fields map[string]reflect.Type) (open bool) {
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, options, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		if strings.Contains(","+options+",", ",inline,") {
			inner := f.Type
			for inner.Kind() == reflect.Pointer {
				inner = inner.Elem()
			}
			if inner.Kind() == reflect.Map || yamlFields(inner, fields) {
				open = true
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		fields[name] = f.Type
	}
	return open
}

// nearestField suggests a field at most a third of its letters away, else one
// whose whole name is part of the key (system_prompt for prompt).
func nearestField(key string, fields map[string]reflect.Type) string {
	best, bestDistance := "", len(key)/3+1
	for name := range fields {
		d := editDistance(strings.ToLower(key), name)
		if d < bestDistance || (d == bestDistance && best != "" && name < best) {
			best, bestDistance = name, d
		}
	}
	if best != "" {
		return best
	}
	for name := range fields {
		if len(name) > 3 && strings.HasSuffix(strings.ToLower(key), "_"+name) && len(name) > len(best) {
			best = name
		}
	}
	return best
}

func editDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diagonal := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := diagonal
			if a[i] != b[j] {
				cost++
			}
			diagonal = row[j+1]
			row[j+1] = min(cost, row[j]+1, diagonal+1)
		}
	}
	return row[len(b)]
}
