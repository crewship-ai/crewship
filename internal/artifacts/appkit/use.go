package appkit

import (
	jsonv2 "encoding/json/v2"
	"maps"
	"slices"
	"strings"
)

// Use is what an App needs from outside app.json: the fields of its data, the
// forms whose answers belong to a person, and its attached files. It is the
// most that can be approved for a reader who has no other access.
type Use struct {
	Collections map[string]CollectionUse
	// Named are the collections app.json names at all, also only to fill them.
	Named   []string
	Answers []Form
	// Files are the attached files readers open or see as they are. A drawing
	// is not one of them: its readers see a PDF.
	Files    []string
	Drawings []Drawing
}

// Drawing is a DXF drawing that an App shows as a PDF.
type Drawing struct{ File, Title string }

// CollectionUse is what the blocks of an App show of one collection.
type CollectionUse struct {
	Fields []string
	// Documents are named one by one; with Rows the App lists all of them.
	Documents []string
	Rows      bool
	// Diary: the team writes the rows and the App says who did.
	Diary bool
	// Photos: cards of the collection show the photos kept with its rows.
	Photos bool
	// Done are the collections whose rows of the same ID say what is done.
	Done []string
}

// Language is the language source is written in; English when it does not say.
func Language(source []byte) string {
	var app struct {
		Lang string `json:"lang"`
	}
	if len(source) > MaxBytes || jsonv2.Unmarshal(source, &app) != nil || !slices.Contains(languages, app.Lang) {
		return languages[0]
	}
	return app.Lang
}

// Title is the name source gives its App.
func Title(source []byte) string {
	var app struct {
		Title string `json:"title"`
	}
	if len(source) > MaxBytes || jsonv2.Unmarshal(source, &app) != nil {
		return ""
	}
	return app.Title
}

// UseOf reads source, which has passed the check of a save.
func UseOf(source []byte) Use {
	use := Use{Collections: map[string]CollectionUse{}}
	var root any
	if len(source) > MaxBytes || jsonv2.Unmarshal(source, &root) != nil {
		return use
	}
	app, _ := root.(map[string]any)
	use.screens(source, app["screens"])
	slices.Sort(use.Named)
	use.Named = slices.Compact(use.Named)
	drawn := map[string]int{}
	for _, drawing := range use.Drawings {
		drawn[drawing.File]++
	}
	for _, file := range Files(source).Files {
		if drawn[file.Path] > 0 { // this mention is the drawing's
			drawn[file.Path]--
			continue
		}
		use.Files = append(use.Files, file.Path)
	}
	slices.Sort(use.Files)
	use.Files = slices.Compact(use.Files)
	return use
}

// screens looks through a list of screens, blocks, columns or tabs, and leaves
// a block it does not know to its source, fields, columns and series.
func (u *Use) screens(source []byte, list any) {
	items, _ := list.([]any)
	for _, item := range items {
		object, _ := item.(map[string]any)
		if id, _ := object["id"].(string); object["type"] == "form" && object["answers"] == true {
			if form, ok := FindForm(source, id); ok {
				u.Answers = append(u.Answers, form)
			}
		}
		if file, ok := object["file"].(string); ok && object["type"] == "drawing" {
			title, _ := object["title"].(string)
			u.Drawings = append(u.Drawings, Drawing{file, title})
		}
		if name, ok := object["collection"].(string); ok && object["type"] == "form" {
			u.Named = append(u.Named, name)
			if object["author"] == true {
				u.diary(name, object["fields"])
			}
		}
		u.data(object)
		for _, inside := range []string{"blocks", "columns", "tabs"} {
			u.screens(source, object[inside])
		}
	}
}

// diary is a form that shows its entries with their authors to every reader.
func (u *Use) diary(name string, fields any) {
	used := u.Collections[name]
	used.Rows, used.Diary = true, true
	used.Fields = append(used.Fields, FormSentAt)
	items, _ := fields.([]any)
	for _, item := range items {
		object, _ := item.(map[string]any)
		if field, ok := object["name"].(string); ok {
			used.Fields = append(used.Fields, field)
		}
	}
	slices.Sort(used.Fields)
	used.Fields = slices.Compact(used.Fields)
	u.Collections[name] = used
}

func (u *Use) data(block map[string]any) {
	from, _ := block["source"].(map[string]any)
	name, _ := from["collection"].(string)
	if name == "" {
		return
	}
	u.Named = append(u.Named, name)
	used := u.Collections[name]
	add := func(v any) {
		if field, ok := v.(string); ok && field != "" {
			used.Fields = append(used.Fields, field)
		}
	}
	if document, ok := from["document"].(string); ok {
		used.Documents = append(used.Documents, document)
	} else {
		used.Rows = true
	}
	if by, ok := from["sort"].(string); ok {
		add(strings.TrimPrefix(by, "-"))
	}
	if done, ok := block["done"].(string); ok && block["type"] == "tasks" {
		u.Named = append(u.Named, done)
		used.Done = append(used.Done, done)
		slices.Sort(used.Done)
		used.Done = slices.Compact(used.Done)
	}
	used.Photos = used.Photos || block["type"] == "cards" && block["photos"] == true
	if block["type"] == "chart" {
		add(block["label"])
	}
	if fields, ok := block["fields"].(map[string]any); ok {
		for _, field := range slices.Sorted(maps.Keys(fields)) {
			add(fields[field])
		}
	}
	for _, list := range []string{"columns", "series"} {
		items, _ := block[list].([]any)
		for _, item := range items {
			object, _ := item.(map[string]any)
			add(object["field"])
		}
	}
	slices.Sort(used.Fields)
	used.Fields = slices.Compact(used.Fields)
	slices.Sort(used.Documents)
	used.Documents = slices.Compact(used.Documents)
	u.Collections[name] = used
}
