package appkit

import (
	jsonv2 "encoding/json/v2"
	"regexp"
	"slices"
	"strings"
	"time"
)

// An entry is one dated row of a collection that an App shows as cards or a
// table, such as a day in a diary. Which collections take entries, and which
// fields one has, comes only from the saved app.json.

// EntryPlace is a collection of a saved App that takes dated entries.
type EntryPlace struct {
	Collection string
	// Label is what people see over it: the block's own title, or else the
	// nearest heading, section, tab or screen it is under.
	Label string
	// DateField holds the day of the entry.
	DateField string
	// Author: the App shows who wrote each entry.
	Author bool
	// Fields are the other fields an entry can fill in.
	Fields []FormField
	// Photos: a card of the collection shows the photos of an entry.
	Photos bool
}

// A field that no block declares as a date is one by its name.
var dateName = regexp.MustCompile(`(?i)(^|[_ -])(date|day|datum|den)$`)

// entryField is a field with how sure its kind is: a form declares it, a table
// formats it, cards only show it.
type entryField struct {
	FormField
	sure int
}

type entrySource struct {
	Collection string `json:"collection"`
	Sort       string `json:"sort"`
}

type entryBlock struct {
	Source  entrySource `json:"source"`
	Columns []struct {
		Field  string `json:"field"`
		Format string `json:"format"`
	} `json:"columns"`
}

// EntryPlaces lists what takes entries in source, in the order of the screens.
// A block that does not pass the check is left out. So is every collection a
// form writes to, whose rows are what people answered, and those of a list of
// tasks, however else the App shows them. The one exception is a team diary:
// each form over it says who wrote an entry, so nobody can take what an agent
// adds for the words of a person, and no form over it is for clients.
func EntryPlaces(source []byte) []EntryPlace {
	var root any
	if len(source) > MaxBytes || jsonv2.Unmarshal(source, &root) != nil {
		return nil
	}
	app, _ := root.(map[string]any)
	if app["schema_version"] != float64(SchemaVersion) {
		return nil
	}
	var order []string
	fields, sorts := map[string][]entryField{}, map[string][]string{}
	labels, taken := map[string]string{}, map[string]bool{}
	diary, withPhotos := map[string]bool{}, map[string]bool{}
	add := func(collection string, field FormField, sure int) {
		if field.Name == "" || field.Name == FormSentAt {
			return
		}
		at := slices.IndexFunc(fields[collection], func(f entryField) bool { return f.Name == field.Name })
		if at < 0 {
			fields[collection] = append(fields[collection], entryField{field, sure})
		} else if sure > fields[collection][at].sure {
			fields[collection][at] = entryField{field, sure}
		}
	}
	visitBlocks(app["screens"], "", func(raw map[string]any, label string) {
		kind, _ := raw["type"].(string)
		switch kind {
		case "form":
			name, _ := raw["collection"].(string)
			form, ok := diaryForm(raw)
			if !ok {
				taken[name] = true
				return
			}
			diary[name] = true
			for _, field := range form.Fields {
				add(name, field, 3)
			}
			return
		case "tasks":
			source, _ := raw["source"].(map[string]any)
			for _, name := range []any{raw["done"], source["collection"]} {
				if name, ok := name.(string); ok {
					taken[name] = true
				}
			}
			return
		case "table", "cards":
		default:
			return
		}
		photos := kind == "cards" && raw["photos"] == true
		c := &checker{ids: map[string]string{}, collectionsUnknown: true}
		c.block("", raw, 0)
		text, err := jsonv2.Marshal(raw)
		var block entryBlock
		if len(c.result.Errors) > 0 || err != nil || jsonv2.Unmarshal(text, &block) != nil {
			return
		}
		name := block.Source.Collection
		if _, shown := labels[name]; !shown {
			if label == "" {
				label = name
			}
			labels[name] = label
			order = append(order, name)
		}
		withPhotos[name] = withPhotos[name] || photos
		sorts[name] = append(sorts[name], strings.TrimPrefix(block.Source.Sort, "-"))
		for _, column := range block.Columns {
			switch column.Format {
			case "number", "percent":
				add(name, FormField{Name: column.Field, Kind: "number"}, 2)
			case "date":
				add(name, FormField{Name: column.Field, Kind: "date"}, 2)
			case "datetime": // a moment, not something to write in a diary
			default:
				add(name, FormField{Name: column.Field, Kind: "long_text"}, 1)
			}
		}
		if kind == "cards" {
			names, _ := raw["fields"].(map[string]any)
			for _, part := range []FormField{
				{Name: "title", Kind: "text", Required: true}, {Name: "date", Kind: "date"}, {Name: "subtitle", Kind: "text"}, {Name: "text", Kind: "long_text"},
				{Name: "status", Kind: "text"}, {Name: "state", Kind: "choice", Options: []string{"ok", "warning", "critical"}},
			} {
				part.Name, _ = names[part.Name].(string)
				add(name, part, 1)
			}
		}
	})
	var places []EntryPlace
	for _, name := range order {
		date := entryDate(fields[name], sorts[name])
		if date == "" && diary[name] {
			// The form asks for no day: the server puts it here.
			date = FormSentAt
		}
		if date == "" || taken[name] {
			continue
		}
		place := EntryPlace{Collection: name, Label: labels[name], DateField: date, Author: diary[name], Photos: withPhotos[name]}
		for _, field := range fields[name] {
			if field.Name != date {
				place.Fields = append(place.Fields, field.FormField)
			}
		}
		if len(place.Fields) > 0 {
			places = append(places, place)
		}
	}
	return places
}

// diaryForm reads a form whose rows always show who wrote them, and that is not
// one a client fills in.
func diaryForm(raw map[string]any) (form Form, ok bool) {
	c := &checker{ids: map[string]string{}, collectionsUnknown: true}
	c.block("", raw, 0)
	text, err := jsonv2.Marshal(raw)
	if len(c.result.Errors) > 0 || err != nil || jsonv2.Unmarshal(text, &form) != nil {
		return form, false
	}
	return form, form.Author && !form.Answers && form.Collection != ""
}

// entryDate is the field that holds the day: one declared as a date, what the
// rows are sorted by when it is named as one, or a shown field named as one.
func entryDate(fields []entryField, sorts []string) string {
	named := func(name string) bool {
		at := slices.IndexFunc(fields, func(f entryField) bool { return f.Name == name })
		return dateName.MatchString(name) && (at < 0 || fields[at].sure == 1)
	}
	for _, field := range fields {
		if field.Kind == "date" {
			return field.Name
		}
	}
	for _, name := range sorts {
		if named(name) {
			return name
		}
	}
	for _, field := range fields {
		if named(field.Name) {
			return field.Name
		}
	}
	return ""
}

// visitBlocks visits every block in a list of screens, blocks, columns or
// tabs, with the title people see over it.
func visitBlocks(list any, over string, visit func(block map[string]any, label string)) {
	items, _ := list.([]any)
	for _, item := range items {
		object, _ := item.(map[string]any)
		label := over
		if title, _ := object["title"].(string); title != "" {
			label = title
		}
		if kind, block := object["type"]; block {
			visit(object, label)
			if text, _ := object["text"].(string); kind == "heading" && text != "" {
				over = text
			}
		}
		for _, inside := range []string{"blocks", "columns", "tabs"} {
			visitBlocks(object[inside], label, visit)
		}
	}
}

// Row checks the values of an entry for one day, by the rules of a form, and
// returns the row to store. The day is its own argument; naming it among the
// values too is fine when it is the same.
func (p EntryPlace) Row(date string, values map[string]any) (map[string]any, error) {
	rest := map[string]any{}
	for name, value := range values {
		if name != p.DateField || value != date {
			rest[name] = value
		}
	}
	row, err := Form{Fields: p.Fields}.Row(rest, time.Time{})
	if err != nil {
		return nil, err
	}
	delete(row, FormSentAt)
	for name, value := range p.Day(date) {
		row[name] = value
	}
	return row, nil
}

// Day is the row of an entry that says nothing yet, such as one with a photo
// whose text is still to be decided about.
func (p EntryPlace) Day(date string) map[string]any {
	row := map[string]any{p.DateField: date}
	if p.Author {
		row[FormSentAt], row[FormShowAuthor] = date, true
	}
	return row
}
