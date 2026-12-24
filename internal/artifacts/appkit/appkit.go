// Package appkit checks app.json, the declaration an App is drawn from when its
// entry point is app.json instead of an HTML file. It is not an artifact type:
// versions, attached files, data collections and access stay those of every
// project artifact.
//
// The vocabulary is closed, like the panel schemas of Pages: a block, a
// property or a value this package does not name is refused with its place in
// the file. There is no expression, markup, style sheet, address or tool name.
// Text is only ever text, and a picture is only ever the path of an attached
// file.
package appkit

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/glb"
)

// EntryPoint makes a project artifact an App Kit App.
const EntryPoint = "app.json"

// SchemaVersion is the only version there is. A saved version 1 file has to
// keep passing and drawing: testdata/v1 holds examples that are never edited.
const SchemaVersion = 1

const dashboardFile = "dashboard.json"

// Limits of one app.json.
const (
	MaxBytes           = 128 << 10
	MaxScreens         = 12
	MaxBlocksPerScreen = 60
	MaxBlocks          = 200
	MaxDepth           = 3
	MaxRows            = 200
	MaxChartPoints     = 50
	MaxImages          = 100
	// MaxProblems bounds each list of a Result.
	MaxProblems = 20
)

// Problem is one finding: where it is, what is wrong and what would be right.
type Problem struct {
	// Path is the place in app.json, such as screens[0].blocks[3].type. It is
	// empty for a problem of the whole file.
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (p Problem) String() string {
	if p.Path == "" {
		return p.Message
	}
	return p.Path + ": " + p.Message
}

// FileRef is one attached file the App shows.
type FileRef struct {
	Path string // path of the attached file
	At   string // place in app.json
	// Picture: shown as a picture, not offered as a file.
	Picture bool
	// Model: shown as a 3D model.
	Model bool
}

// Result is a complete check. Errors stop a save; warnings do not.
type Result struct {
	Errors   []Problem
	Warnings []Problem
	Files    []FileRef
	// More counts the errors left out of Errors.
	More int
}

// Error is a refused app.json. It is an invalid version to every caller that
// does not know App Kit.
type Error struct {
	Problems []Problem
	More     int
}

func (e *Error) Error() string {
	var out strings.Builder
	out.WriteString("app.json is not valid:")
	for _, p := range e.Problems {
		out.WriteString("\n- " + p.String())
	}
	if e.More > 0 {
		fmt.Fprintf(&out, "\n- and %d more", e.More)
	}
	return out.String()
}

func (e *Error) Unwrap() error { return artifacts.ErrVersionInvalid }

// Err returns the errors of r as one error, or nil.
func (r Result) Err() error {
	if len(r.Errors) == 0 {
		return nil
	}
	return &Error{Problems: r.Errors, More: r.More}
}

// Missing lists each file the App shows for which has reports false, once.
func (r Result) Missing(has func(path string) bool) []FileRef {
	seen := map[string]bool{}
	var out []FileRef
	for _, f := range r.Files {
		if !seen[f.Path] && !has(f.Path) {
			out = append(out, f)
		}
		seen[f.Path] = true
	}
	return out
}

// MissingWarnings words Missing for the author.
func (r Result) MissingWarnings(has func(path string) bool) []Problem {
	var out []Problem
	for _, f := range r.Missing(has) {
		if len(out) == MaxProblems {
			break
		}
		out = append(out, Problem{f.At, fmt.Sprintf("%s is not attached to this version yet; attach it before you share the App", quote(f.Path))})
	}
	return out
}

// TypeWarnings names each attached file the App shows as a picture or a model
// although the server found something else in it. mediaType gives the type stored with
// the file, or an empty string when it is not attached.
func (r Result) TypeWarnings(mediaType func(path string) string) []Problem {
	seen := map[string]bool{}
	var out []Problem
	for _, f := range r.Files {
		kind := mediaType(f.Path)
		wrong := ""
		switch {
		case kind == "" || seen[f.Path]:
		case f.Picture && !slices.Contains(pictureTypes, kind):
			wrong = "%s is not a PNG, JPEG, GIF or WebP picture inside, so readers see its description instead; attach a real picture under this path"
		case f.Model && kind != glb.MediaType:
			wrong = "%s was not checked as a 3D model, so readers cannot turn it; attach the GLB file again under this path"
		}
		if wrong == "" {
			continue
		}
		seen[f.Path] = true
		if len(out) == MaxProblems {
			break
		}
		out = append(out, Problem{f.At, fmt.Sprintf(wrong, quote(f.Path))})
	}
	return out
}

// pictureTypes are what the browser draws: isVersionImage in
// lib/pages/version-files.ts has the same list.
var pictureTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// CheckFiles checks the App of a complete source manifest.
func CheckFiles(files map[string]artifacts.VersionFile) Result {
	c := &checker{ids: map[string]string{}, sources: files}
	source := files[EntryPoint]
	if source.MediaType != "application/json" {
		c.fail("", "app.json must have the media type application/json")
	}
	if _, ok := files[artifacts.InteractiveMarkerPath]; ok {
		c.fail("", "an App made of blocks runs no scripts; remove interactive.json, or use index.html as the entry point")
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if foreignScreen(name, files[name].MediaType) {
			c.fail("", "%s would be a second way to show the App; remove it, or use index.html as the entry point", quote(name))
		}
	}
	if dashboard, ok := files[dashboardFile]; ok {
		collections, err := artifacts.ParseDashboardCollections(dashboard.Content)
		if err != nil || dashboard.MediaType != "application/json" {
			c.fail("", `dashboard.json is not valid; it is {"schema_version":1,"collections":["name"]} with the media type application/json`)
			c.collectionsUnknown = true
		}
		c.collections = collections
	}
	c.check(source.Content)
	return c.result
}

// foreignScreen reports a source file that shows something by itself: an HTML
// screen or a deck. An App made of blocks has exactly one description.
func foreignScreen(name, mediaType string) bool {
	extension := strings.ToLower(path.Ext(name))
	kind, _, _ := strings.Cut(strings.ToLower(mediaType), ";")
	kind = strings.TrimSpace(kind)
	return name == "deck.json" || extension == ".html" || extension == ".htm" || extension == ".xhtml" || kind == "text/html" || kind == "application/xhtml+xml"
}

// Files lists the attached files an app.json shows, whatever else is wrong
// with it. It judges nothing.
func Files(source []byte) Result {
	c := &checker{ids: map[string]string{}, collectionsUnknown: true}
	c.check(source)
	return Result{Files: c.result.Files}
}

type checker struct {
	result             Result
	collections        []string
	collectionsUnknown bool
	sources            map[string]artifacts.VersionFile
	ids                map[string]string // id to the place that took it
	screenBlocks       int
	blocks             int
}

func (c *checker) fail(at, format string, args ...any) {
	if len(c.result.Errors) >= MaxProblems {
		c.result.More++
		return
	}
	c.result.Errors = append(c.result.Errors, Problem{at, fmt.Sprintf(format, args...)})
}

func (c *checker) warn(at, format string, args ...any) {
	if len(c.result.Warnings) < MaxProblems {
		c.result.Warnings = append(c.result.Warnings, Problem{at, fmt.Sprintf(format, args...)})
	}
}

func (c *checker) check(raw []byte) {
	if len(raw) > MaxBytes {
		c.fail("", "app.json is too large; the limit is %d bytes", MaxBytes)
		return
	}
	var root any
	// Version 2 of encoding/json refuses duplicate names and invalid UTF-8.
	if err := jsonv2.Unmarshal(raw, &root); err != nil {
		c.fail("", "app.json is not valid JSON%s", syntaxDetail(raw, err))
		return
	}
	// A later version has other rules, so nothing else in it can be judged. It
	// is refused as a whole and never replaced by index.html.
	if object, ok := root.(map[string]any); ok {
		if version, ok := object["schema_version"].(float64); ok && version > SchemaVersion {
			c.fail("schema_version", "%v is newer than this Crewship supports; use %d, or update Crewship", version, SchemaVersion)
			return
		}
	}
	c.object("", root,
		required("schema_version", func(at string, v any) {
			if v != float64(SchemaVersion) {
				c.fail(at, "must be %d", SchemaVersion)
			}
		}),
		required("title", c.text(200)),
		optional("lang", c.oneOf(languages...)),
		optional("theme", c.theme),
		optional("logo", c.image(false)),
		required("screens", c.list(1, MaxScreens, c.screen)),
	)
}

func syntaxDetail(raw []byte, err error) string {
	var syntax *jsontext.SyntacticError
	if !errors.As(err, &syntax) {
		return ""
	}
	offset := min(max(int(syntax.ByteOffset), 0), len(raw))
	detail := "syntax error"
	if errors.Is(err, jsontext.ErrDuplicateName) {
		detail = "a name is used twice in one object"
	}
	return fmt.Sprintf(" (line %d: %s)", 1+bytes.Count(raw[:offset], []byte("\n")), detail)
}

func (c *checker) theme(at string, v any) {
	theme := c.object(at, v,
		optional("style", c.oneOf("clean", "editorial", "vivid", "crewship")),
		optional("accent", c.color),
		optional("radius", c.oneOf("none", "small", "large")),
		optional("mode", c.oneOf("auto", "light", "dark")),
		optional("density", c.oneOf("compact", "comfortable")),
	)
	accent, _ := theme["accent"].(string)
	if !validColor(accent) {
		return
	}
	// Drawing corrects the colour, so this only explains the difference.
	background, change := "#ffffff", "darker"
	if theme["mode"] == "dark" {
		background, change = "#111111", "lighter"
	}
	if contrast(accent, background) < 3 {
		c.warn(join(at, "accent"), "%s is hard to read on the background; text and buttons use a %s shade of it", accent, change)
	}
}

func (c *checker) screen(at string, v any) {
	c.screenBlocks = 0
	c.object(at, v,
		required("id", c.id),
		required("title", c.text(80)),
		required("blocks", c.blockList(0)),
	)
}

// blockList checks blocks that sit inside depth containers.
func (c *checker) blockList(depth int) check {
	return c.list(1, MaxBlocksPerScreen, func(at string, v any) { c.block(at, v, depth) })
}

// languages an App can say its own few words in: WORDS in lib/pages/app-kit/language.ts.
var languages = []string{"en", "cs"}

var blockTypes = []string{"hero", "heading", "text", "metric", "chart", "table", "cards", "gallery", "file", "model", "drawing", "tasks", "form", "section", "columns", "tabs"}

func (c *checker) block(at string, v any, depth int) {
	c.blocks++
	c.screenBlocks++
	if c.screenBlocks == MaxBlocksPerScreen+1 {
		c.fail(at, "a screen has at most %d blocks, nested ones included", MaxBlocksPerScreen)
	}
	if c.blocks == MaxBlocks+1 {
		c.fail(at, "an App has at most %d blocks", MaxBlocks)
	}
	block, ok := v.(map[string]any)
	if !ok {
		c.fail(at, "must be an object")
		return
	}
	kind, ok := block["type"].(string)
	if !ok || !slices.Contains(blockTypes, kind) {
		if _, present := block["type"]; !present {
			c.fail(join(at, "type"), "is missing; use %s", choices(blockTypes))
		} else {
			c.oneOf(blockTypes...)(join(at, "type"), block["type"])
		}
		return
	}
	if kind == "section" || kind == "columns" || kind == "tabs" {
		if depth++; depth > MaxDepth {
			c.fail(at, "sections, columns and tabs nest at most %d deep", MaxDepth)
			return
		}
	}
	fields := append([]field{required("id", c.id), required("type", func(string, any) {})}, c.blockFields(kind, depth)...)
	c.object(at, v, fields...)
	if kind == "form" {
		_, collection := block["collection"]
		if answers, _ := block["answers"].(bool); collection == answers {
			c.fail(at, `needs either a collection, where every entry is a new row, or "answers": true, where each person has one set of answers`)
		}
	}
	if kind == "tasks" {
		source, _ := block["source"].(map[string]any)
		if done, ok := block["done"].(string); ok && done == source["collection"] {
			c.fail(join(at, "done"), "needs a collection of its own; new tasks written to %s would undo what people ticked", quote(done))
		}
	}
	// It opens from a button beside the title.
	if _, info := block["info"]; info && block["title"] == nil && block["label"] == nil {
		c.fail(join(at, "title"), "is missing; info is opened from a button beside it")
	}
	if kind == "gallery" {
		_, images := block["images"]
		_, source := block["source"]
		_, data := block["fields"]
		if images == source || source != data {
			c.fail(at, "needs either images, or source and fields")
		}
	}
}

func (c *checker) blockFields(kind string, depth int) []field {
	switch kind {
	case "hero":
		return []field{
			required("title", c.text(120)),
			optional("subtitle", c.text(300)),
			optional("image", c.image(false)),
			optional("align", c.oneOf("left", "center")),
		}
	case "heading":
		return []field{required("text", c.text(200)), required("level", c.whole(1, 3))}
	case "text":
		return []field{required("content", c.list(1, 50, c.prose))}
	case "metric":
		return []field{
			required("label", c.text(80)),
			optional("info", c.text(300)),
			required("source", c.documentSource),
			required("fields", c.dataFields("value", "", "delta", "", "target", "")),
			optional("unit", c.text(16)),
			optional("format", c.oneOf("number", "percent")),
			optional("good", c.oneOf("up", "down")),
		}
	case "chart":
		names := map[string]bool{}
		return []field{
			required("title", c.text(120)),
			optional("info", c.text(300)),
			required("kind", c.oneOf("bar", "line")),
			required("source", c.rowsSource(MaxChartPoints)),
			required("label", c.dataField),
			required("series", c.list(1, 5, func(at string, v any) {
				series := c.object(at, v, required("field", c.dataField), required("name", c.text(60)))
				name, _ := series["name"].(string)
				name = strings.TrimFunc(name, invisible)
				if name != "" && names[name] {
					c.fail(join(at, "name"), "%s is already the name of another series of this chart", quote(name))
				}
				names[name] = true
			})),
			optional("unit", c.text(16)),
		}
	case "table":
		return []field{
			required("title", c.text(120)),
			optional("info", c.text(300)),
			required("source", c.rowsSource(MaxRows)),
			required("columns", c.list(1, 12, func(at string, v any) {
				c.object(at, v,
					required("field", c.dataField),
					required("label", c.text(60)),
					// percent is a share: 0.15 is 15 %. date is a day without a
					// time; datetime is a moment, shown in the reader's time.
					optional("format", c.oneOf("text", "number", "percent", "date", "datetime")),
					optional("align", c.oneOf("left", "center", "right")),
				)
			})),
		}
	case "cards":
		return []field{
			optional("title", c.text(120)),
			optional("info", c.text(300)),
			required("source", c.rowsSource(MaxRows)),
			// state is ok, warning or critical; status is the words beside it.
			required("fields", c.dataFields("title", "", "date", "", "subtitle", "", "text", "", "image", "image_alt", "image_alt", "image", "status", "", "state", "status")),
			// Photos the server keeps beside a row; app.json never names one.
			optional("photos", c.boolean),
		}
	case "gallery":
		return []field{
			optional("title", c.text(120)),
			optional("layout", c.oneOf("grid", "strip")),
			optional("images", c.list(1, MaxImages, c.image(true))),
			optional("source", c.rowsSource(MaxImages)),
			optional("fields", c.dataFields("image", "alt", "alt", "", "caption", "")),
		}
	case "file":
		return []field{required("file", c.attached), required("title", c.text(120)), optional("description", c.text(300))}
	case "model":
		return []field{
			required("title", c.text(120)),
			required("file", c.model),
			// Shown until the model is loaded and where it cannot be drawn; a model
			// a person adds from their device has none.
			optional("image", c.image(false)),
			optional("description", c.text(300)),
		}
	case "drawing":
		return []field{required("title", c.text(120)), required("file", c.drawing), optional("description", c.text(300))}
	case "tasks":
		return []field{
			required("title", c.text(120)),
			optional("info", c.text(300)),
			required("source", c.rowsSource(MaxRows)),
			required("fields", c.dataFields("title", "", "note", "", "due", "")),
			// The rows of this collection say which tasks are done, by their ID.
			required("done", c.collection),
		}
	case "form":
		return []field{
			required("title", c.text(120)),
			optional("collection", c.collection),
			optional("answers", c.boolean),
			required("fields", c.list(1, MaxFormFields, c.formField(map[string]bool{}))),
			optional("submit", c.text(40)),
			optional("author", c.boolean),
		}
	case "section":
		return []field{optional("title", c.text(120)), optional("info", c.text(300)), required("blocks", c.blockList(depth))}
	case "columns":
		return []field{required("columns", c.list(2, 4, func(at string, v any) {
			c.object(at, v, optional("width", c.whole(1, 3)), required("blocks", c.blockList(depth)))
		}))}
	case "tabs":
		return []field{required("tabs", c.list(2, 8, func(at string, v any) {
			c.object(at, v, required("id", c.id), required("title", c.text(60)), required("blocks", c.blockList(depth)))
		}))}
	}
	return nil
}

func (c *checker) prose(at string, v any) {
	part := c.object(at, v, optional("paragraph", c.text(4000)), optional("list", c.list(1, 50, c.text(500))))
	if part != nil && (part["paragraph"] == nil) == (part["list"] == nil) {
		c.fail(at, "needs either a paragraph or a list")
	}
}

func (c *checker) image(caption bool) check {
	return func(at string, v any) {
		object, _ := v.(map[string]any)
		decorative := object["decorative"] == true
		// An empty alt is how HTML marks a decorative picture.
		silent := decorative && object["alt"] == ""
		alt := c.text(300)
		if silent {
			alt = func(string, any) {}
		}
		fields := []field{required("file", c.picture), optional("alt", alt), optional("decorative", c.boolean)}
		if caption {
			fields = append(fields, optional("caption", c.text(300)))
		}
		image := c.object(at, v, fields...)
		if image == nil {
			return
		}
		if _, described := image["alt"]; (described && !silent) == decorative {
			c.fail(join(at, "alt"), `describe the picture in alt, or set "decorative": true when it says nothing on its own; not both`)
		}
	}
}

func (c *checker) picture(at string, v any) {
	before := len(c.result.Files)
	c.attached(at, v)
	if len(c.result.Files) == before {
		return
	}
	c.result.Files[before].Picture = true
	name := strings.ToLower(v.(string))
	for _, extension := range []string{".png", ".jpg", ".jpeg", ".gif", ".webp"} {
		if strings.HasSuffix(name, extension) {
			return
		}
	}
	c.fail(at, "%s cannot be shown as a picture; use PNG, JPEG, GIF or WebP", quote(v.(string)))
}

func (c *checker) model(at string, v any) {
	before := len(c.result.Files)
	c.attached(at, v)
	if len(c.result.Files) == before {
		return
	}
	c.result.Files[before].Model = true
	if !strings.HasSuffix(strings.ToLower(v.(string)), ".glb") {
		c.fail(at, "%s cannot be shown as a 3D model; export it as GLB (binary glTF 2.0)", quote(v.(string)))
	}
}

func (c *checker) drawing(at string, v any) {
	before := len(c.result.Files)
	c.attached(at, v)
	if len(c.result.Files) > before && !strings.HasSuffix(strings.ToLower(v.(string)), ".dxf") {
		c.fail(at, "%s cannot be shown as a drawing; export it as DXF, or show a PDF with a file block", quote(v.(string)))
	}
}

func (c *checker) attached(at string, v any) {
	name, ok := v.(string)
	if !ok {
		c.fail(at, "must be the path of an attached file")
		return
	}
	// No list of schemes: a colon in the first part is what would make any
	// path an address.
	if first, _, _ := strings.Cut(name, "/"); strings.Contains(first, ":") || strings.HasPrefix(name, "//") {
		c.fail(at, "%s is an address; attach the file to the App and use its path, which has no colon before the first slash", quote(name))
		return
	}
	if strings.TrimFunc(name, invisible) != name {
		c.fail(at, "%s starts or ends with a space or a character that cannot be seen; use the exact path of the attached file", quote(name))
		return
	}
	if !artifacts.ValidAttachedPath(name) {
		c.fail(at, "%s is not the path of an attached file, such as photos/a.jpg", quote(name))
		return
	}
	if _, ok := c.sources[name]; ok {
		c.fail(at, "%s is a source file of the App and cannot be attached; attach the file under another path", quote(name))
		return
	}
	c.result.Files = append(c.result.Files, FileRef{Path: name, At: at})
}

func (c *checker) documentSource(at string, v any) {
	c.object(at, v, required("collection", c.collection), required("document", func(at string, v any) {
		if name, ok := v.(string); !ok || !artifacts.ValidDataName(name) {
			c.fail(at, "must be the ID of a document in the collection")
		}
	}))
}

func (c *checker) rowsSource(limit int) check {
	return func(at string, v any) {
		c.object(at, v,
			required("collection", c.collection),
			optional("sort", func(at string, v any) {
				name, ok := v.(string)
				if name = strings.TrimPrefix(name, "-"); !ok || !validField(name) {
					c.fail(at, `must be a field, such as "amount", or "-amount" for the highest first`)
				}
			}),
			optional("limit", c.whole(1, limit)),
		)
	}
}

func (c *checker) collection(at string, v any) {
	name, ok := v.(string)
	switch {
	case !ok || !artifacts.ValidDataName(name):
		c.fail(at, "must be the name of a data collection")
	case c.collectionsUnknown || slices.Contains(c.collections, name):
	case len(c.collections) == 0:
		c.fail(at, `%s is not declared; add dashboard.json with {"schema_version":1,"collections":[%s]}`, quote(name), quote(name))
	default:
		c.fail(at, "%s is not declared in dashboard.json%s", quote(name), suggest(name, c.collections))
	}
}

// dataFields checks an object that names one data field per property. Pairs
// are a property and the property it cannot be without; the first property is
// always required.
func (c *checker) dataFields(pairs ...string) check {
	return func(at string, v any) {
		fields := []field{required(pairs[0], c.dataField)}
		for i := 2; i < len(pairs); i += 2 {
			fields = append(fields, optional(pairs[i], c.dataField))
		}
		object := c.object(at, v, fields...)
		for i := 0; i < len(pairs); i += 2 {
			name, needs := pairs[i], pairs[i+1]
			if needs == "" || object[name] == nil || object[needs] != nil {
				continue
			}
			c.fail(join(at, needs), "is missing; %s needs it", name)
		}
	}
}

func (c *checker) dataField(at string, v any) {
	if name, ok := v.(string); !ok || !validField(name) {
		c.fail(at, "must be the name of a field in the data")
	}
}

// id checks the lasting name of a screen, a tab or a block. It is unique in the
// whole App, so a link to it survives a move and a new title.
func (c *checker) id(at string, v any) {
	id, ok := v.(string)
	if !ok || !validID(id) {
		c.fail(at, "must be 1 to 64 lower-case letters, digits or hyphens and start with a letter or a digit")
		return
	}
	if first, taken := c.ids[id]; taken {
		c.fail(at, "%s is already used by %s", quote(id), first)
		return
	}
	c.ids[id] = at
}

func (c *checker) color(at string, v any) {
	if color, ok := v.(string); !ok || !validColor(color) {
		c.fail(at, "must be a colour such as #11645C")
	}
}

func (c *checker) boolean(at string, v any) {
	if _, ok := v.(bool); !ok {
		c.fail(at, "must be true or false")
	}
}

func (c *checker) whole(low, high int) check {
	return func(at string, v any) {
		if n, ok := v.(float64); !ok || n != math.Trunc(n) || n < float64(low) || n > float64(high) {
			c.fail(at, "must be a whole number from %d to %d", low, high)
		}
	}
}
