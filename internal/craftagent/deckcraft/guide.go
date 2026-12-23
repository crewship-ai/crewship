package deckcraft

import "encoding/json"

// guide is what each tool is for, in the words an agent searches with (craft_tools ranks by the words of a
// tool's name and description).
var guide = map[string]string{
	"document.inspect": "Read the outline of the presentation: every slide with its number, title, layout, whether it is hidden, and its speaker notes; also the layouts slide.new can use. not_kept lists what any saved change would lose; when it is there, tell the person before you change anything. Osnova prezentace, snímky, poznámky.",
	"slide.inspect":    "Read one slide by number: its objects with ids, kinds, positions and texts, tables cell by cell, charts, and the speaker notes. Read it again after every saved change, ids may differ in a new version. Přečti snímek.",
	"text.set":         "Change the text of one object on a slide (title, text box, shape) by its id from slide.inspect; for a table also give row and column. Replaces the whole text of the object; a new line starts a paragraph, a tab at its start makes it a sub-point. Uprav text, nadpis, odrážky, buňku tabulky.",
	"slide.notes":      "Set the speaker notes of a slide. Replaces the notes. Poznámky pro řečníka.",
	"slide.new":        "Add a slide, at the end or at a position (at), with a title and body text and one of the presentation's layouts. Přidej snímek.",
	"slide.duplicate":  "Copy a slide; the copy comes right after it. Zkopíruj snímek.",
	"slide.hide":       "Hide a slide when presenting (hidden: true) or show it again (hidden: false). Skryj snímek.",
	"slide.move":       "Move a slide; to is its number afterwards. Přesuň snímek, změň pořadí.",
	"slide.delete":     "Delete one slide by number. Then tell the person which slide you deleted, by number and title. Smaž snímek.",
	"insert.picture":   "Put a picture on a slide from a file of yours: source is its full path in /output/<your agent>/ or /crew/shared/ (PNG or JPEG, up to 10 MB and 64 million pixels; convert any other picture to one of them first), alt says what it shows. rect places it; left out, it lands in the middle at its own size. Vlož obrázek, logo, fotku.",
	batch:              "Make several changes as one new version, all or nothing. Prefer it for changes that belong together. Slide numbers count as they are at that step, so a step after slide.new, slide.move or slide.delete uses the new numbers.",
}

var describes = map[string]map[string]any{
	"slide":  {"type": "integer", "minimum": 1, "description": "slide number, from 1"},
	"at":     {"type": "integer", "minimum": 1, "description": "number the new slide gets; the end when left out"},
	"to":     {"type": "integer", "minimum": 1, "description": "number the slide has afterwards"},
	"hidden": {"type": "boolean"},
	"id":     {"type": "integer", "description": "object id from slide.inspect"},
	"row":    {"type": "integer", "minimum": 1, "description": "table row, from 1"},
	"column": {"type": "integer", "minimum": 1, "description": "table column, from 1"},
	"text":   {"type": "string"},
	"title":  {"type": "string"},
	"body":   {"type": "string", "description": "one paragraph a line; a tab at its start makes it a sub-point"},
	"source": {"type": "string", "description": "full path of the picture, /output/<your agent>/… or /crew/shared/…"},
	"alt":    {"type": "string", "description": "what the picture shows, for people who can't see it"},
	"rect":   {"type": "array", "items": map[string]string{"type": "number"}, "minItems": 4, "maxItems": 4, "description": "left, top, width, height in points"},
	"layout": {"type": "string", "description": "layout name from document.inspect"},
}

func schema(tool string) json.RawMessage {
	s := map[string]any{"type": "object", "additionalProperties": false}
	if tool == batch {
		s["required"] = []string{"commands"}
		s["properties"] = map[string]any{"commands": map[string]any{"type": "array", "minItems": 1, "maxItems": maxSteps,
			"items": map[string]any{"type": "object", "required": []string{"command", "params"}, "additionalProperties": false,
				"properties": map[string]any{"command": map[string]string{"type": "string"}, "params": map[string]string{"type": "object"}}}}}
	} else {
		properties := map[string]any{}
		for _, names := range takes[tool] {
			for _, n := range names {
				properties[n] = describes[n]
			}
		}
		s["properties"] = properties
		if needed := takes[tool][0]; len(needed) != 0 {
			s["required"] = needed
		}
	}
	raw, _ := json.Marshal(s)
	return raw
}
