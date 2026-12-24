package wordcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

const exportName = "document.pdf"

var _ craftagent.PDFExporter = (*Adapter)(nil)

// ExportPDF draws a saved document with the engine's own PDF export: the final
// text, as Word's No Markup shows it. strict makes the engine refuse a
// character no font here can draw, instead of leaving a box in its place.
func (a *Adapter) ExportPDF(ctx context.Context, doc craftagent.Document, saved []byte) (craftagent.PDFExport, error) {
	none := craftagent.PDFExport{}
	m, err := parseModel(saved)
	if err != nil {
		return none, err
	}
	text, err := visibleText(m.top)
	if err != nil {
		return none, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	var comments map[string]json.RawMessage
	var changes []json.RawMessage
	if len(m.top["comments"]) != 0 && json.Unmarshal(m.top["comments"], &comments) != nil ||
		len(m.top["revisions"]) != 0 && json.Unmarshal(m.top["revisions"], &changes) != nil {
		return none, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	e, err := a.engine(ctx, doc)
	if err != nil {
		return none, err
	}
	out, err := a.exec(ctx, e, saved, exportName, func(input, output string) []string {
		params, _ := json.Marshal(map[string]any{"path": output, "strict": true, "markup": false})
		return []string{"run", "--file", input, "--cmd", "file.exportPdf=" + string(params)}
	})
	if err != nil {
		return none, err
	}
	if out.failed {
		// The engine names the character or the font; the rest is not the agent's to fix.
		if _, why, ok := strings.Cut(out.stderr, "file.exportPdf"); ok {
			why = strings.ReplaceAll(strings.Trim(why, " :\n"), out.root+"/", "")
			return none, &craftagent.Refusal{Reason: craftagent.ReasonNotSavable, Message: "The Word document can't be drawn as a PDF; nothing was created.",
				Hint: "Read detail.engine. Change the text in the Word document, or tell the person.", Retry: craftagent.RetryFix, Detail: map[string]string{"engine": strings.ToValidUTF8(why[:min(len(why), 300)], "")}}
		}
		return none, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if !bytes.HasPrefix(out.file, []byte("%PDF-")) {
		return none, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return craftagent.PDFExport{PDF: out.file, Text: text, Comments: len(comments), Changes: len(changes)}, nil
}

// visibleText is the text of the body and of its headers and footers that a
// page shows: not what a tracked change deleted, not hidden text.
func visibleText(top map[string]json.RawMessage) (string, error) {
	var out strings.Builder
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			if v["kind"] != "para" {
				for _, x := range v {
					walk(x)
				}
				return
			}
			raw, _ := json.Marshal(v)
			var b block
			if json.Unmarshal(raw, &b) != nil {
				return
			}
			lens, off := b.runLens(), 0
			for k, n := range lens {
				var run struct {
					Props map[string]any `json:"props"`
				}
				_ = json.Unmarshal(b.Runs[k], &run)
				if run.Props["del"] == nil && run.Props["moveFrom"] == nil && run.Props["hidden"] != true {
					out.WriteString(b.Text[off : off+n])
				}
				off += n
			}
			if lens == nil {
				out.WriteString(b.Text)
			}
			out.WriteByte('\n')
		}
	}
	body, err := semantic(top["body"])
	if err != nil {
		return "", err
	}
	walk(body)
	var parts map[string]struct {
		Kind   string          `json:"kind"`
		Blocks json.RawMessage `json:"blocks"`
	}
	if len(top["parts"]) != 0 && json.Unmarshal(top["parts"], &parts) != nil {
		return "", craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	used, err := usedPages(top)
	if err != nil {
		return "", err
	}
	for _, id := range used {
		if blocks, err := semantic(parts[id].Blocks); err == nil {
			walk(blocks)
		}
	}
	return out.String(), nil
}

// usedPages are the parts the last section shows on its pages.
func usedPages(top map[string]json.RawMessage) ([]string, error) {
	if len(top["lastSection"]) == 0 {
		return nil, nil
	}
	var s struct {
		Headers, Footers struct {
			Default *json.Number `json:"default"`
		}
		TitlePage bool `json:"titlePage"`
	}
	if err := json.Unmarshal(top["lastSection"], &s); err != nil {
		return nil, err
	}
	var out []string
	for _, id := range []*json.Number{s.Headers.Default, s.Footers.Default} {
		if id != nil && !s.TitlePage {
			out = append(out, id.String())
		}
	}
	return out, nil
}
