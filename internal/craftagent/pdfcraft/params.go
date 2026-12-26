package pdfcraft

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// fileArguments name files on disk in PdfCraft's tool schemas. The engine runs
// confined to a directory holding only the document, but an agent call never
// names a file at all.
var fileArguments = []string{"path", "paths", "out", "out_dir", "file", "files", "directories", "image", "certificate"}

// actionArguments would give an annotation or field a link, an action or a
// script. None of the offered tools takes one; refused at any depth.
var actionArguments = []string{"url", "uri", "href", "link", "action", "actions", "js", "javascript", "script", "launch", "submit"}

// toolParams parses an agent's parameters for tool and binds them to the one
// open document. The engine checks the rest against its own schema (unknown
// arguments are refused there).
func toolParams(tool string, raw json.RawMessage) (map[string]any, error) {
	params := map[string]any{}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &params); err != nil || params == nil {
			return nil, craftagent.Refuse(craftagent.ReasonInvalid, nil)
		}
	}
	for _, k := range fileArguments {
		if _, ok := params[k]; ok {
			// Bookmark paths are one-based indexes within the current document.
			if k == "path" && strings.HasPrefix(tool, "bookmark_") {
				if path, ok := params[k].([]any); ok && len(path) > 0 && len(path) <= 128 {
					for _, part := range path {
						if n := num(part); n == 0 || float64(n) != part {
							return nil, craftagent.Refuse(craftagent.ReasonInvalid, nil)
						}
					}
					continue
				}
			}
			return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"argument": k, "why": "a call never names a file"})
		}
	}
	for k, v := range params {
		// form_fill's values are keyed by the document's own field names.
		if tool == "form_fill" && k == "values" {
			continue
		}
		if key, bad := actionArgument(k, v, 0); bad {
			return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"argument": key, "why": "links, actions and scripts are not available to agents"})
		}
	}
	if tool == "comment_add" {
		if kind, _ := params["type"].(string); kind == "attachment" {
			return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"argument": "type", "why": "an attachment comment embeds a file"})
		}
	}
	params["doc"] = 1
	return params, nil
}

// changes describes a saved write without document content.
func changes(tool string, params map[string]any) []craftagent.Change {
	page := func() string {
		if n, ok := params["page"].(float64); ok && n >= 1 {
			return "page:" + strconv.Itoa(int(n))
		}
		return ""
	}
	count := func(key string) int {
		switch v := params[key].(type) {
		case []any:
			return len(v)
		case map[string]any:
			return len(v)
		}
		return 1
	}
	switch tool {
	case "comment_add":
		kind, _ := params["type"].(string)
		if len(kind) > 20 {
			kind = ""
		}
		return []craftagent.Change{{Kind: "annotation", Target: joinTarget(page(), kind), Count: 1}}
	case "comment_reply":
		return []craftagent.Change{{Kind: "annotation", Target: joinTarget(page(), "reply"), Count: 1}}
	case "form_fill":
		return []craftagent.Change{{Kind: "form_field", Count: count("values")}}
	case "measure_distance", "measure_area", "measure_perimeter", "form_add_field", "form_add_field_table", "page_add_text":
		return []craftagent.Change{{Kind: "page", Target: joinTarget(page(), tool), Count: 1}}
	case "bookmark_add", "bookmark_delete", "bookmark_set_style", "bookmark_set_page", "bookmark_rename", "doc_set_info", "page_number":
		return []craftagent.Change{{Kind: "document", Target: tool, Count: 1}}
	case "page_reverse", "page_rotate", "page_move", "page_duplicate":
		return []craftagent.Change{{Kind: "page", Target: tool[len("page_"):], Count: count("pages")}}
	case "page_delete":
		return []craftagent.Change{{Kind: "page", Target: "delete", Count: count("pages")}}
	case "redact_mark", "redact_apply":
		return []craftagent.Change{{Kind: "redaction", Target: strings.TrimPrefix(tool, "redact_")}}
	case "text_replace", "text_edit":
		target := ""
		if n, ok := params["page"].(float64); ok && n >= 1 {
			target = "page:" + strconv.Itoa(int(n))
		}
		return []craftagent.Change{{Kind: "text", Target: target}}
	case "comment_edit", "comment_delete":
		return []craftagent.Change{{Kind: "annotation", Target: joinTarget(page(), strings.TrimPrefix(tool, "comment_")), Count: 1}}
	case "page_insert_blank":
		target := "insert_blank"
		if n, ok := params["at"].(float64); ok && n >= 1 {
			target += ":" + strconv.Itoa(int(n))
		}
		return []craftagent.Change{{Kind: "page", Target: target, Count: 1}}
	}
	return []craftagent.Change{{Kind: "document"}}
}

func joinTarget(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + " " + b
}

// warnings are the engine's warnings of a tool result (characters a font
// cannot draw, errors of form scripts that still ran), bounded.
func warnings(result json.RawMessage) []string {
	var r struct {
		Warnings []json.RawMessage `json:"warnings"`
	}
	if json.Unmarshal(result, &r) != nil {
		return nil
	}
	var out []string
	for _, w := range r.Warnings {
		if len(out) == 10 {
			break
		}
		var s string
		if json.Unmarshal(w, &s) != nil {
			s = string(w)
		}
		if len(s) > 300 {
			s = s[:300]
		}
		out = append(out, s)
	}
	return out
}

// skipReasons are text_replace's reasons for leaving a match alone, with what
// the agent can do about each.
var skipReasons = []struct{ key, text string }{
	{"missing_glyphs", "the text's own font has no such characters in the PDF. text_edit can write them: it rewrites a whole paragraph (its number is in text_paragraphs) and may use another font"},
	{"spans_paragraphs", "the match runs over two paragraphs. Replace each part on its own"},
	{"scanned_text", "it is a scanned picture of text, which can't be replaced"},
	{"not_editable", "it is outside the page's own paragraphs, such as in a form field or a comment. Use form_fill or comment_edit there"},
	{"refused", "the paragraph can't be rewritten"},
}

// leftAlone says why text_replace changed nothing, or not every match.
func leftAlone(result json.RawMessage) []string {
	var r struct {
		Replaced  *int           `json:"replaced"`
		Skipped   int            `json:"skipped"`
		SkippedBy map[string]int `json:"skipped_by"`
	}
	if json.Unmarshal(result, &r) != nil || r.Replaced == nil {
		return nil
	}
	if *r.Replaced == 0 && r.Skipped == 0 {
		return []string{"No text on these pages matches `find`. text_find or text_extract shows the text as the PDF holds it."}
	}
	var out []string
	named := 0
	for _, reason := range skipReasons {
		if n := r.SkippedBy[reason.key]; n > 0 {
			out = append(out, fmt.Sprintf("Not replaced (%d): %s.", n, reason.text))
			named += n
		}
	}
	if n := r.Skipped - named; n > 0 {
		out = append(out, fmt.Sprintf("Not replaced (%d): PdfCraft gave no reason.", n))
	}
	return out
}

type signature struct {
	Field        string `json:"field"`
	Signed       bool   `json:"signed"`
	Status       string `json:"status"`
	Modification string `json:"modification"`
}

// signatureLosses compares PdfCraft's signature verdicts before and after the
// change: a signature the change made invalid, or one that disappeared, is a
// loss. A signature that was already invalid stays the person's concern.
func signatureLosses(beforeRaw, afterRaw json.RawMessage) []craftagent.Loss {
	var before, after struct {
		Signatures []signature `json:"signatures"`
	}
	if json.Unmarshal(beforeRaw, &before) != nil || json.Unmarshal(afterRaw, &after) != nil {
		return []craftagent.Loss{{Part: "signatures", Reason: "unverified"}}
	}
	var out []craftagent.Loss
	for i, b := range before.Signatures {
		if !b.Signed {
			continue
		}
		part := fmt.Sprintf("signature:%d", i+1)
		var a *signature
		for j := range after.Signatures {
			if after.Signatures[j].Field == b.Field {
				a = &after.Signatures[j]
				break
			}
		}
		switch {
		case a == nil || !a.Signed:
			out = append(out, craftagent.Loss{Part: part, Reason: "removed"})
		case b.Modification != "disallowed" && a.Modification == "disallowed":
			out = append(out, craftagent.Loss{Part: part, Reason: "change_not_permitted_by_signature"})
		case b.Status != "invalid" && a.Status == "invalid":
			out = append(out, craftagent.Loss{Part: part, Reason: "invalidated"})
		}
	}
	return out
}

// stillHolding warns when applied redactions left the removed text in places
// PdfCraft does not clear by itself (bookmarks, attachments, comments, XMP).
func stillHolding(result json.RawMessage) []string {
	var r struct {
		StillHolding struct {
			Total int `json:"total"`
		} `json:"still_holding"`
	}
	if json.Unmarshal(result, &r) != nil || r.StillHolding.Total == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%d other places (bookmarks, attachments, comments or metadata) still hold the removed text", r.StillHolding.Total)}
}

// actionArgument finds a key of actionArguments in k and below v.
func actionArgument(k string, v any, depth int) (string, bool) {
	lower := strings.ToLower(k)
	for _, a := range actionArguments {
		if lower == a {
			return k, true
		}
	}
	if depth > 32 {
		return k, true
	}
	switch x := v.(type) {
	case map[string]any:
		for kk, vv := range x {
			if key, bad := actionArgument(kk, vv, depth+1); bad {
				return key, true
			}
		}
	case []any:
		for _, vv := range x {
			if key, bad := actionArgument("", vv, depth+1); bad {
				return key, true
			}
		}
	}
	return "", false
}
