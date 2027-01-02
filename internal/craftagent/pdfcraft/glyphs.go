package pdfcraft

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

const (
	// maxGlyphs bounds the characters looked at one by one after a refusal,
	// each in a document opened anew, and maxGlyphsBytes the document.
	maxGlyphs      = 8
	maxGlyphsBytes = 16 << 20
)

// lacksGlyphs reports whether text_replace left a match alone because the
// font of its paragraph can't draw the new text.
func lacksGlyphs(result json.RawMessage) bool {
	var r struct {
		SkippedBy map[string]int `json:"skipped_by"`
	}
	return json.Unmarshal(result, &r) == nil && r.SkippedBy["missing_glyphs"] > 0
}

// missingGlyphs refuses a text_replace whose new text the PDF's font can't
// draw, and names the characters. Nothing is saved, also when other matches
// could be replaced: the person asked for one change. The engine says only
// that something is missing, so each new character is tried on its own.
func (a *Adapter) missingGlyphs(ctx context.Context, doc craftagent.Document, params map[string]any, base []byte) error {
	find, _ := params["find"].(string)
	replace, _ := params["replace"].(string)
	var suspects []string
	for _, r := range replace {
		if c := string(r); !unicode.IsSpace(r) && !strings.ContainsRune(find, r) && !slices.Contains(suspects, c) {
			suspects = append(suspects, c)
		}
	}
	// A font of a PDF lacks an accented letter sooner than a plain one.
	slices.SortStableFunc(suspects, func(x, y string) int { return min(len(y), 2) - min(len(x), 2) })
	suspects = suspects[:min(len(suspects), maxGlyphs)]
	detail := map[string]any{"problem": "missing_characters"}
	if missing := a.lacking(ctx, doc, params, base, suspects); len(missing) > 0 {
		detail["missing"] = missing
	} else if len(suspects) > 0 {
		detail["missing_among"] = suspects
	}
	r := craftagent.Refuse(craftagent.ReasonInvalid, detail)
	r.Message = "The font of this text in the PDF does not have every character of the new text. Nothing was changed."
	r.Hint = "Write the paragraph with text_edit, which can use another font for them (text_paragraphs gives its number), or tell the person which characters are missing. Never put a similar character in their place, such as c for č."
	return r
}

// lacking are those of chars the font can't draw where the text is replaced;
// none when that can't be told.
func (a *Adapter) lacking(ctx context.Context, doc craftagent.Document, params map[string]any, base []byte, chars []string) []string {
	if len(chars) == 0 || len(base) > maxGlyphsBytes {
		return nil
	}
	steps := []step{{Tool: "js_enabled", Args: map[string]any{"enabled": false}}}
	for i, c := range chars {
		args := maps.Clone(params)
		args["doc"], args["replace"] = i+1, c
		steps = append(steps, step{Tool: "doc_open"}, step{Tool: "text_replace", Args: args})
	}
	res, err := a.run(ctx, doc, base, steps)
	if err != nil {
		return nil
	}
	var out []string
	for i, c := range chars {
		if lacksGlyphs(res.result(2 + 2*i)) {
			out = append(out, c)
		}
	}
	return out
}
