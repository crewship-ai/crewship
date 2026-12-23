package appkit

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// A form adds one row to a collection each time a person sends it. The version
// of app.json the person sees declares its fields, and the server checks every
// value against that declaration.

// Limits of a form.
const (
	MaxFormFields = 20
	maxShortText  = 200
	maxLongText   = 4000
	// Every whole number up to here is exact in a browser too.
	maxNumber = 1 << 53
)

// FormSentAt is the field of a row in which the server puts the time it was
// sent, so no field of a form can have this name.
const FormSentAt = "sent_at"

// FormShowAuthor marks a row whose sender was told, by the form itself, that
// their name is shown with it. The name is not stored: readers of the row get
// the person who wrote it last.
const FormShowAuthor = "show_author"

var formKinds = []string{"text", "long_text", "number", "date", "choice", "yes_no"}

// formField checks one field; names holds those of the fields before it.
func (c *checker) formField(names map[string]bool) check {
	return func(at string, v any) {
		options := map[string]bool{}
		object := c.object(at, v,
			required("name", func(at string, v any) {
				name, ok := v.(string)
				switch {
				case !ok || !validField(name):
					c.fail(at, "must be the name of a field, 1 to 128 bytes without control characters")
				case name == FormSentAt, name == FormShowAuthor:
					c.fail(at, "%s is filled in by the server; use another name", quote(name))
				case names[name]:
					c.fail(at, "%s is already the name of another field of this form", quote(name))
				}
				names[name] = true
			}),
			required("label", c.text(80)),
			required("kind", c.oneOf(formKinds...)),
			optional("required", c.boolean),
			optional("options", c.list(1, 50, func(at string, v any) {
				c.text(120)(at, v)
				option, _ := v.(string)
				if options[option] {
					c.fail(at, "%s is already an option of this field", quote(option))
				}
				options[option] = true
			})),
		)
		kind, _ := object["kind"].(string)
		switch _, has := object["options"]; {
		case kind == "choice" && !has:
			c.fail(join(at, "options"), "is missing; a choice needs a list of what can be chosen")
		case kind != "choice" && has:
			c.fail(join(at, "options"), "only a field of the kind choice has options")
		}
	}
}

// Form is a form of a saved App.
type Form struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Collection is where a sent form becomes a row; empty with Answers.
	Collection string `json:"collection"`
	// Answers: each person has one set of answers, kept outside the data of
	// the App, so its readers do not see them.
	Answers bool `json:"answers"`
	// Author: readers of the row see who sent it.
	Author bool        `json:"author"`
	Fields []FormField `json:"fields"`
}

// FormField is one question of a form.
type FormField struct {
	Name     string   `json:"name"`
	Label    string   `json:"label"`
	Kind     string   `json:"kind"`
	Required bool     `json:"required"`
	Options  []string `json:"options"`
}

// FindForm returns the form with this ID, or false when source has none that
// passes the check.
func FindForm(source []byte, id string) (Form, bool) { return find[Form](source, id, "form") }

// TaskList is a list of things to do in a saved App.
type TaskList struct {
	ID     string `json:"id"`
	Source struct {
		Collection string `json:"collection"`
	} `json:"source"`
	// Done is the collection whose rows say which tasks are done.
	Done string `json:"done"`
}

// FindTasks is FindForm for a list of tasks.
func FindTasks(source []byte, id string) (TaskList, bool) {
	return find[TaskList](source, id, "tasks")
}

// find reads one block of a saved App that passes the check. The first block
// with an ID is the one that has it.
func find[T any](source []byte, id, kind string) (T, bool) {
	var root any
	var none, out T
	if !validID(id) || len(source) > MaxBytes || jsonv2.Unmarshal(source, &root) != nil {
		return none, false
	}
	app, _ := root.(map[string]any)
	if app["schema_version"] != float64(SchemaVersion) {
		return none, false
	}
	block := findBlock(app["screens"], id)
	if block["type"] != kind {
		return none, false
	}
	c := &checker{ids: map[string]string{}, collectionsUnknown: true}
	c.block("", block, 0)
	if len(c.result.Errors) > 0 {
		return none, false
	}
	raw, err := jsonv2.Marshal(block)
	if err != nil || jsonv2.Unmarshal(raw, &out) != nil {
		return none, false
	}
	return out, true
}

// findBlock looks through a list of screens, blocks, columns or tabs.
func findBlock(list any, id string) map[string]any {
	items, _ := list.([]any)
	for _, item := range items {
		object, _ := item.(map[string]any)
		if _, block := object["type"]; block && object["id"] == id {
			return object
		}
		for _, inside := range []string{"blocks", "columns", "tabs"} {
			// The columns of a table hold no blocks, so nothing is found there.
			if found := findBlock(object[inside], id); found != nil {
				return found
			}
		}
	}
	return nil
}

// FormProblem is what is wrong with one answer. Code is one of required, type,
// characters, long, number, date, choice, unknown and empty, for an interface
// that says it in its own words; Limit belongs to long.
type FormProblem struct {
	// Field is the name of the field, empty for a problem of the whole form.
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Limit   int    `json:"limit,omitempty"`
}

// FormError is a form that was not saved, with every problem of it.
type FormError struct{ Problems []FormProblem }

func (e *FormError) Error() string { return "form answers are not valid" }

// Row checks the values sent for f and returns the row to store. It holds the
// declared fields that were filled in and the time, and nothing else.
func (f Form) Row(values map[string]any, sent time.Time) (map[string]any, error) {
	row := map[string]any{}
	var problems []FormProblem
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if len(problems) < MaxFormFields && !slices.ContainsFunc(f.Fields, func(field FormField) bool { return field.Name == name }) {
			problems = append(problems, FormProblem{Field: name, Code: "unknown", Message: "is not a field of this form"})
		}
	}
	for _, field := range f.Fields {
		value, problem := field.read(values[field.Name])
		switch {
		case problem != nil:
			problem.Field = field.Name
			problems = append(problems, *problem)
		case value != nil:
			row[field.Name] = value
		case field.Required:
			problems = append(problems, FormProblem{Field: field.Name, Code: "required", Message: "is required"})
		}
	}
	if len(problems) == 0 && len(row) == 0 {
		problems = append(problems, FormProblem{Code: "empty", Message: "nothing is filled in"})
	}
	if len(problems) > 0 {
		return nil, &FormError{problems}
	}
	row[FormSentAt] = sent.UTC().Format(time.RFC3339)
	if f.Author {
		row[FormShowAuthor] = true
	}
	return row, nil
}

// Draft checks values that are not finished yet: every value has to fit its
// field, but nothing is required. It returns what to keep.
func (f Form) Draft(values map[string]any) (map[string]any, error) {
	open := f
	open.Fields = slices.Clone(f.Fields)
	for i := range open.Fields {
		open.Fields[i].Required = false
	}
	row, err := open.Row(values, time.Time{})
	var invalid *FormError
	if errors.As(err, &invalid) && len(invalid.Problems) == 1 && invalid.Problems[0].Code == "empty" {
		return map[string]any{}, nil
	}
	delete(row, FormSentAt)
	return row, err
}

// read returns the value to store, or nil when nothing was filled in.
func (f FormField) read(v any) (any, *FormProblem) {
	wrong := func(code, message string) (any, *FormProblem) {
		return nil, &FormProblem{Code: code, Message: message}
	}
	if v == nil {
		return nil, nil
	}
	switch f.Kind {
	case "number":
		n, ok := v.(float64)
		if !ok {
			return wrong("type", "must be a number")
		}
		if math.Abs(n) > maxNumber {
			return wrong("number", "is too large a number")
		}
		return n, nil
	case "yes_no":
		if _, ok := v.(bool); !ok {
			return wrong("type", "must be true or false")
		}
		return v, nil
	}
	s, ok := v.(string)
	if !ok {
		return wrong("type", "must be text")
	}
	if strings.TrimFunc(s, invisible) == "" {
		return nil, nil
	}
	switch f.Kind {
	case "date":
		if _, err := time.Parse(time.DateOnly, s); err != nil {
			return wrong("date", "must be a day written as YYYY-MM-DD")
		}
		return s, nil
	case "choice":
		if !slices.Contains(f.Options, s) {
			return wrong("choice", "is not one of the options")
		}
		return s, nil
	}
	if f.Kind == "long_text" {
		return problemOr(LongText(s, maxLongText))
	}
	return problemOr(writtenText(s, maxShortText, ""))
}

func problemOr(s string, problem *FormProblem) (any, *FormProblem) {
	if problem != nil {
		return nil, problem
	}
	return s, nil
}

// LongText is what a person wrote on several lines, as it is kept, or what is
// wrong with it.
func LongText(s string, limit int) (string, *FormProblem) {
	return writtenText(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s), limit, "\n\t")
}

// writtenText allows the characters of lines beside those that can be seen.
func writtenText(s string, limit int, lines string) (string, *FormProblem) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > limit {
		return "", &FormProblem{Code: "long", Message: fmt.Sprintf("has %d characters; the limit is %d", utf8.RuneCountInString(s), limit), Limit: limit}
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unprintable(r) && !strings.ContainsRune(lines, r) }) {
		return "", &FormProblem{Code: "characters", Message: "contains a character that cannot be stored"}
	}
	return s, nil
}
