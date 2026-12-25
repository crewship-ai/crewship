package craftagent

import (
	"context"
	"encoding/json"
	"log/slog"
)

// MaxStartBytes bounds what craft_create adds to its answer, so that starting
// a document never costs more context than looking the same things up. The tool
// that fills a document has to fit (StartFits). The answer passes the sidecar,
// 2 MiB, and the clients: Claude takes 25,000 tokens of a tool, Codex 10,000.
const MaxStartBytes = 12 << 10

// startTools says what an agent needs to fill a new document of one
// application. Names the policy or the installed engine lacks are skipped.
type startTools struct {
	read string // reads the whole small document, without parameters
	// batch writes many things in one call; single are the tools used when it
	// is not offered. also comes with either.
	batch string
	// first is shown before the tools that match a search as well.
	first string
	// next tells an agent that reads the document that one call of first does
	// a whole change.
	next         string
	single, also []string
}

var startOf = map[string]startTools{
	"wordcraft": {read: "read_document", batch: "insert_blocks", single: []string{"insert_paragraph", "insert_table", "set_paragraph_style"}},
	"gridcraft": {read: "inspect_workbook", batch: "edit_workbook", first: "edit_workbook", next: "To change this workbook call edit_workbook once: it writes values, formulas and formats (bold, number formats, colours, widths) and makes charts and sheets in one saved version. Do not write values with another tool first.", single: []string{"write_range"}, also: []string{"insert_chart"}},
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

// next adds to the answer of a read how to make a change in one call, when this
// run may make it. The read of the whole document also brings the tool's
// schema, so nothing has to be looked up before the change.
func (c Catalog) next(b Binding, read string, out *Outcome) {
	want := startOf[c.App]
	t, ok := c.Find(want.first)
	if want.next == "" || !b.Write || !ok || out.Refusal != nil {
		return
	}
	out.Next = &NextStep{Hint: want.next}
	if read == want.read && len(t.InputSchema) != 0 {
		out.Next.Schemas = map[string]StartSchema{t.Name: {Description: t.Description, InputSchema: t.InputSchema}}
	}
}

// StartFits says whether the start of a new document has room for the schema of
// this tool beside the names of all tools the policy knows. An agent that is not
// shown the tool that fills a document writes it in many small steps instead.
func StartFits(app string, tool EngineTool) bool {
	out := &Start{Schemas: map[string]StartSchema{tool.Name: {Description: tool.Description, InputSchema: tool.InputSchema}}}
	for _, t := range MustPolicy(app).Tools {
		out.Tools = append(out.Tools, t.Name)
	}
	raw, err := json.Marshal(out)
	return err == nil && len(raw) <= MaxStartBytes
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
		if t, offered := c.Find(want.batch); offered {
			slog.WarnContext(ctx, "The schema of the tool that fills a new document does not fit its start", "app", c.App, "tool", t.Name, "schema_bytes", len(t.InputSchema)+len(t.Description), "limit", MaxStartBytes)
		}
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
