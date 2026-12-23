package appkit

import (
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"
)

// Reader is what somebody without access to the App may have of it.
type Reader struct {
	// Fields are the fields of each collection.
	Fields map[string][]string
	// Forms are the forms this reader answers.
	Forms []string
	// Without are files whose blocks are left out.
	Without []string
	// left notes what is left out, for LeftOut.
	left *leftOut
}

// Why a block is left out for a reader.
const (
	LeftNoField = "no_approved_field"
	LeftForm    = "form_not_approved"
	LeftFile    = "file_not_approved"
)

// LeftBlock is a block that a reader does not get. Title is empty when the
// block has none.
type LeftBlock struct {
	Title  string `json:"title"`
	Type   string `json:"type"`
	Screen string `json:"screen"`
	Reason string `json:"reason"`
}

type leftOut struct {
	screen string
	blocks []LeftBlock
}

// LeftOut lists the blocks that ForReader leaves out of source, in the order of
// the App. Containers that end up empty are not listed, only what was in them.
func LeftOut(source []byte, r Reader) []LeftBlock {
	r.left = &leftOut{blocks: []LeftBlock{}}
	_, _ = ForReader(source, r)
	return r.left.blocks
}

func (r Reader) note(block map[string]any, reason string) {
	if r.left == nil {
		return
	}
	kind, _ := block["type"].(string)
	title, _ := block["title"].(string)
	if title == "" { // a metric has a label instead
		title, _ = block["label"].(string)
	}
	r.left.blocks = append(r.left.blocks, LeftBlock{title, kind, r.left.screen, reason})
}

// NoField stands where a block needs a field its reader may not know of. No
// value is ever sent for it, so the place stays empty.
const NoField = "-"

// ForReader is source without what names something r may not have: the forms of
// others, with their questions, and the fields of the data that are not r's,
// with their labels. A block that has nothing else to show goes too, and so
// does a container left empty; one that needs two parts but keeps only one
// becomes a section. ok is false when nothing is left to show. source has
// passed the check of a save, and so does the result.
func ForReader(source []byte, r Reader) (out []byte, ok bool) {
	var root any
	if len(source) > MaxBytes || jsonv2.Unmarshal(source, &root) != nil {
		return nil, false
	}
	app, _ := root.(map[string]any)
	screens, _ := app["screens"].([]any)
	kept := []any{}
	for _, item := range screens {
		if screen, _ := item.(map[string]any); r.left != nil {
			r.left.screen, _ = screen["title"].(string)
		}
		kept = append(kept, r.parts([]any{item})...)
	}
	if len(kept) == 0 {
		return nil, false
	}
	app["screens"] = kept
	out, err := jsonv2.Marshal(app, jsonv2.Deterministic(true))
	return out, err == nil
}

// WithoutBlocks is source with one screen that shows a dash.
func WithoutBlocks(source []byte) []byte {
	var root any
	_ = jsonv2.Unmarshal(source, &root)
	app, _ := root.(map[string]any)
	screens, _ := app["screens"].([]any)
	if len(screens) == 0 {
		return source
	}
	first, _ := screens[0].(map[string]any)
	if !dash(first) {
		return source
	}
	app["screens"] = []any{first}
	out, err := jsonv2.Marshal(app, jsonv2.Deterministic(true))
	if err != nil {
		return source
	}
	return out
}

// dash leaves only a dash on a screen, and reports whether it had a block.
func dash(screen map[string]any) bool {
	blocks, _ := screen["blocks"].([]any)
	if len(blocks) == 0 {
		return false
	}
	block, _ := blocks[0].(map[string]any)
	screen["blocks"] = []any{map[string]any{"id": block["id"], "type": "text", "content": []any{map[string]any{"paragraph": "–"}}}}
	return true
}

// Opening is source with the screen an App opens on. The other screens keep
// only their titles, for the bar above it. ok is false when there is no such
// screen. source has passed the check of a save, and so does the result.
func Opening(source []byte) (out []byte, ok bool) {
	var root any
	if len(source) > MaxBytes || jsonv2.Unmarshal(source, &root) != nil {
		return nil, false
	}
	app, _ := root.(map[string]any)
	screens, _ := app["screens"].([]any)
	if len(screens) == 0 {
		return nil, false
	}
	for _, item := range screens[1:] {
		screen, _ := item.(map[string]any)
		if !dash(screen) {
			return nil, false
		}
	}
	out, err := jsonv2.Marshal(app, jsonv2.Deterministic(true))
	return out, err == nil
}

// parts keeps the screens, columns or tabs that still hold a block.
func (r Reader) parts(parts []any) []any {
	kept := []any{}
	for _, item := range parts {
		part, _ := item.(map[string]any)
		blocks, _ := part["blocks"].([]any)
		if blocks = r.blocks(blocks); len(blocks) > 0 {
			part["blocks"] = blocks
			kept = append(kept, part)
		}
	}
	return kept
}

func (r Reader) blocks(blocks []any) []any {
	kept := []any{}
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		switch kind, _ := block["type"].(string); kind {
		case "form":
			if id, _ := block["id"].(string); !slices.Contains(r.Forms, id) {
				r.note(block, LeftForm)
				continue
			}
		case "file", "drawing", "model":
			if file, _ := block["file"].(string); slices.Contains(r.Without, file) {
				r.note(block, LeftFile)
				continue
			}
		case "section":
			if len(r.parts([]any{block})) == 0 {
				continue
			}
		case "columns", "tabs":
			parts, _ := block[kind].([]any)
			parts = r.parts(parts)
			if len(parts) == 0 {
				continue
			}
			block[kind] = parts
			if len(parts) == 1 {
				only, _ := parts[0].(map[string]any)
				section := map[string]any{"id": block["id"], "type": "section", "blocks": only["blocks"]}
				if title, ok := only["title"]; ok {
					section["title"] = title
				}
				block = section
			}
		default:
			if !r.data(block) {
				r.note(block, LeftNoField)
				continue
			}
		}
		kept = append(kept, block)
	}
	return kept
}

// data takes the fields r may not have out of a block, and reports whether it
// still shows something.
func (r Reader) data(block map[string]any) bool {
	source, _ := block["source"].(map[string]any)
	if source == nil {
		return true
	}
	collection, _ := source["collection"].(string)
	may := func(field any) bool {
		name, _ := field.(string)
		return slices.Contains(r.Fields[collection], name)
	}
	if by, ok := source["sort"].(string); ok && !may(strings.TrimPrefix(by, "-")) {
		delete(source, "sort")
	}
	for _, list := range []string{"columns", "series"} {
		items, ok := block[list].([]any)
		if !ok {
			continue
		}
		items = slices.DeleteFunc(items, func(item any) bool {
			object, _ := item.(map[string]any)
			return !may(object["field"])
		})
		if len(items) == 0 {
			return false
		}
		block[list] = items
	}
	if label, ok := block["label"]; ok && block["type"] == "chart" && !may(label) {
		block["label"] = NoField
	}
	fields, ok := block["fields"].(map[string]any)
	if !ok {
		return true
	}
	shows := false
	for name, field := range fields {
		if may(field) {
			shows = true
		} else {
			delete(fields, name)
		}
	}
	main, needs := "title", map[string]string{"image": "image_alt", "state": "status"}
	switch block["type"] {
	case "metric":
		main = "value"
	case "gallery":
		main, needs = "image", map[string]string{"image": "alt"}
	}
	if fields[main] == nil {
		if main != "title" {
			return false // the block is about this one
		}
		fields[main] = NoField
	}
	for name, other := range needs {
		if fields[name] != nil && fields[other] == nil {
			fields[other] = NoField
		}
	}
	if fields["image"] == nil {
		delete(fields, "image_alt")
	}
	return shows
}
