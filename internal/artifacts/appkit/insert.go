package appkit

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
)

// Placement is a new attached file and where the App shows it.
type Placement struct {
	// After is the ID of the block the file follows. Empty means the last block
	// that shows files or, when there is none, a new screen for documents.
	After string
	// Title is what the App calls the file; of a picture its description.
	Title string
	Path  string
	// Picture: the file joins the gallery it follows, or starts one.
	Picture bool
	// Download: a 3D model that cannot be drawn is a file like any other.
	Download bool
}

// ErrNoPlace: the App has no block with the ID in Placement.After.
var ErrNoPlace = errors.New("the App has no such block")

// FullError says which limit of an App one more file would exceed.
type FullError struct{ Message string }

func (e *FullError) Error() string { return e.Message }

type placedBlock struct {
	block  map[string]any
	at     jsontext.Pointer
	screen int
}

// Insert adds p to source and returns the new app.json with the ID of the
// screen that shows it. What the author wrote stays as it is, byte for byte.
// The caller checks the result like any other save.
func Insert(source []byte, p Placement) (next []byte, screen string, err error) {
	var root struct {
		Lang    string           `json:"lang"`
		Screens []map[string]any `json:"screens"`
	}
	if len(source) > MaxBytes || jsonv2.Unmarshal(source, &root) != nil || len(root.Screens) == 0 {
		return nil, "", ErrNoPlace
	}
	used := map[string]bool{}
	var blocks []placedBlock
	for i, item := range root.Screens {
		walkBlocks(item, jsontext.Pointer("/screens/"+strconv.Itoa(i)), i, used, func(b placedBlock) { blocks = append(blocks, b) })
	}
	var after *placedBlock
	for i, b := range blocks {
		if p.After != "" && b.block["id"] == p.After || p.After == "" && showsFiles(b.block) {
			after = &blocks[i]
		}
	}
	if after == nil && p.After != "" {
		return nil, "", ErrNoPlace
	}
	if p.Picture && after != nil && after.block["type"] == "gallery" {
		if images, _ := after.block["images"].([]any); len(images) > 0 {
			if len(images) >= MaxImages {
				return nil, "", &FullError{fmt.Sprintf("A gallery holds at most %d pictures and this one has them all. Remove some, or add the picture elsewhere.", MaxImages)}
			}
			screen, _ = root.Screens[after.screen]["id"].(string)
			next, err = insertAfter(source, after.at+jsontext.Pointer("/images/"+strconv.Itoa(len(images)-1)), picture{p.Path, p.Title})
			return checkedSize(next, screen, err)
		}
	}
	if len(blocks) >= MaxBlocks {
		return nil, "", &FullError{fmt.Sprintf("An App holds at most %d blocks and this one has them all. Remove some, or put the file in another App.", MaxBlocks)}
	}
	block := newBlock(p, used)
	if after == nil && len(root.Screens) < MaxScreens {
		title := "Documents"
		if root.Lang == "cs" {
			title = "Dokumenty"
		}
		screen = unusedID("documents", used)
		next, err = insertAfter(source, jsontext.Pointer("/screens/"+strconv.Itoa(len(root.Screens)-1)), struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Blocks []any  `json:"blocks"`
		}{screen, title, []any{block}})
	} else {
		last := len(root.Screens) - 1
		at := jsontext.Pointer("")
		if after != nil {
			last, at = after.screen, after.at
		} else if list, _ := root.Screens[last]["blocks"].([]any); len(list) > 0 {
			at = jsontext.Pointer(fmt.Sprintf("/screens/%d/blocks/%d", last, len(list)-1))
		}
		count := 0
		for _, b := range blocks {
			if b.screen == last {
				count++
			}
		}
		if count >= MaxBlocksPerScreen {
			return nil, "", &FullError{fmt.Sprintf("A screen holds at most %d blocks and this one has them all. Remove some, or add the file on another screen.", MaxBlocksPerScreen)}
		}
		screen, _ = root.Screens[last]["id"].(string)
		next, err = insertAfter(source, at, block)
	}
	return checkedSize(next, screen, err)
}

func checkedSize(next []byte, screen string, err error) ([]byte, string, error) {
	if err != nil {
		return nil, "", err
	}
	if len(next) > MaxBytes {
		return nil, "", &FullError{fmt.Sprintf("The description of an App holds at most %d KiB and this one is full. Remove some blocks, or put the file in another App.", MaxBytes>>10)}
	}
	return next, screen, nil
}

// showsFiles: a block a person looks for documents and pictures at.
func showsFiles(block map[string]any) bool {
	return block["type"] == "file" || block["type"] == "drawing" || block["type"] == "model" || block["type"] == "gallery"
}

type picture struct {
	File string `json:"file"`
	Alt  string `json:"alt"`
}

func newBlock(p Placement, used map[string]bool) any {
	if p.Picture {
		return struct {
			ID     string    `json:"id"`
			Type   string    `json:"type"`
			Images []picture `json:"images"`
		}{unusedID("gallery", used), "gallery", []picture{{p.Path, p.Title}}}
	}
	kind := "file"
	switch extension := path.Ext(p.Path); {
	case strings.EqualFold(extension, ".dxf"):
		kind = "drawing"
	case strings.EqualFold(extension, ".glb") && !p.Download:
		kind = "model"
	}
	return struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		Title string `json:"title"`
		File  string `json:"file"`
	}{unusedID(kind, used), kind, p.Title, p.Path}
}

func unusedID(name string, used map[string]bool) string {
	id := name
	for n := 2; used[id]; n++ {
		id = name + "-" + strconv.Itoa(n)
	}
	return id
}

// walkBlocks visits every block in a screen, column, tab or block, in the
// order they are read, and collects the IDs of everything.
func walkBlocks(in map[string]any, at jsontext.Pointer, screen int, used map[string]bool, visit func(placedBlock)) {
	if id, ok := in["id"].(string); ok {
		used[id] = true
	}
	for _, inside := range []string{"blocks", "columns", "tabs"} {
		list, _ := in[inside].([]any)
		for i, item := range list {
			object, ok := item.(map[string]any)
			if !ok {
				continue
			}
			where := at.AppendToken(inside).AppendToken(strconv.Itoa(i))
			if _, block := object["type"]; block {
				visit(placedBlock{object, where, screen})
			}
			walkBlocks(object, where, screen, used, visit)
		}
	}
}

// insertAfter writes value into source as the next item behind the object at
// the pointer, which is in a list.
func insertAfter(source []byte, at jsontext.Pointer, value any) ([]byte, error) {
	raw, err := jsonv2.Marshal(value)
	if err != nil {
		return nil, err
	}
	d := jsontext.NewDecoder(bytes.NewReader(source))
	for {
		token, err := d.ReadToken()
		if err != nil {
			return nil, ErrNoPlace
		}
		if token.Kind() == '}' && d.StackPointer() == at {
			end := d.InputOffset()
			next := make([]byte, 0, len(source)+len(raw)+2)
			next = append(append(next, source[:end]...), ",\n"...)
			return append(append(next, raw...), source[end:]...), nil
		}
	}
}
