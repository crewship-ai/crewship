package craftagent

import (
	"context"
	"encoding/json"
)

// MaxStartBytes bounds what craft_create adds to its answer, so that starting
// a document never costs more context than looking the same things up.
const MaxStartBytes = 8 << 10

// startTools says what an agent needs to fill a new document of one
// application. Names the policy or the installed engine lacks are skipped.
type startTools struct {
	read string // reads the whole small document, without parameters
	// batch writes many things in one call; single are the tools used when it
	// is not offered. also comes with either.
	batch string
	// first is shown before the tools that match a search as well.
	first        string
	single, also []string
}

var startOf = map[string]startTools{
	"wordcraft": {read: "read_document", batch: "insert_blocks", single: []string{"insert_paragraph", "insert_table", "set_paragraph_style"}},
	"gridcraft": {read: "inspect_workbook", batch: "edit_workbook", first: "edit_workbook", single: []string{"write_range"}, also: []string{"insert_chart"}},
	"deckcraft": {read: "document.inspect", batch: "slides.insert", single: []string{"command.batch", "slide.new", "text.set"}},
	"figcraft":  {read: "page.list", batch: "command.batch", also: []string{"node.create"}},
	"cadcraft":  {read: "drawing.inspect", single: []string{"line", "pline", "circle", "mtext"}},
	"pdfcraft":  {read: "doc_info", single: []string{"page_add_text", "page_insert_blank"}},
}

// Start is everything a first change of a new document needs: what it holds,
// the names of its tools and the schemas of those that fill it.
type Start struct {
	// Document is the result of reading it, at Version.
	Document json.RawMessage `json:"document,omitempty"`
	Read     string          `json:"read,omitempty"`
	// Tools names every tool the document offers now.
	Tools   []string               `json:"tools"`
	Schemas map[string]StartSchema `json:"schemas,omitempty"`
}

type StartSchema struct {
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Start answers for a document that was just made. It changes nothing; an
// error or a nil Start means that the agent looks these things up itself.
func (s *Service) Start(ctx context.Context, a Adapter, b Binding) (*Start, error) {
	c, err := s.Catalog(ctx, a, b)
	if err != nil {
		return nil, err
	}
	want := startOf[c.App]
	out := &Start{Tools: make([]string, 0, len(c.Tools)), Schemas: map[string]StartSchema{}}
	for _, t := range c.Tools {
		out.Tools = append(out.Tools, t.Name)
	}
	size := func() int {
		raw, err := json.Marshal(out)
		if err != nil {
			return MaxStartBytes + 1
		}
		return len(raw)
	}
	if size() > MaxStartBytes {
		return nil, nil
	}
	add := func(name string) bool {
		t, ok := c.Find(name)
		if !ok || len(t.InputSchema) == 0 {
			return false
		}
		out.Schemas[name] = StartSchema{Description: t.Description, InputSchema: t.InputSchema}
		if size() > MaxStartBytes {
			delete(out.Schemas, name)
			return false
		}
		return true
	}
	if want.batch == "" || !add(want.batch) {
		for _, name := range want.single {
			add(name)
		}
	}
	for _, name := range want.also {
		add(name)
	}
	if _, ok := c.Find(want.read); ok {
		if read := s.Call(ctx, a, b, Call{Tool: want.read}); read.Refusal == nil && read.Version == c.Version {
			out.Document, out.Read = read.Result, want.read
			if size() > MaxStartBytes {
				out.Document, out.Read = nil, ""
			}
		}
	}
	return out, nil
}
