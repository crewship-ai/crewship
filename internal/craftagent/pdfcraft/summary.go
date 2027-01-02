package pdfcraft

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// Summarize is the sentence the person confirms before a change of original
// content runs (KONTRAKT 7b). It names what changes and where, quoting only
// the agent's own find and replace text, bounded.
func (a *Adapter) Summarize(_ context.Context, doc craftagent.Document, t craftagent.Tool, call craftagent.Call) (string, error) {
	var p map[string]any
	if len(call.Params) != 0 && json.Unmarshal(call.Params, &p) != nil {
		return "", craftagent.Refuse(craftagent.ReasonInvalid, nil)
	}
	name := clip(strings.TrimSpace(doc.Name), 80)
	if name == "" {
		name = "the PDF"
	}
	var s string
	switch t.Name {
	case "doc_set_info":
		s = fmt.Sprintf("Set the %q property of %s to %q.", clip(str(p["key"]), 40), name, clip(str(p["value"]), 60))
	case "page_add_text":
		s = fmt.Sprintf("Add %q on page %d of %s.", clip(str(p["text"]), 60), num(p["page"]), name)
	case "bookmark_delete", "bookmark_rename", "bookmark_set_page", "bookmark_set_style":
		action := map[string]string{"bookmark_delete": "Delete", "bookmark_rename": "Rename", "bookmark_set_page": "Change the destination of", "bookmark_set_style": "Change the style of"}[t.Name]
		s = fmt.Sprintf("%s bookmark %v in %s.", action, p["path"], name)
	case "page_delete":
		s = fmt.Sprintf("Delete %s of %s. PdfCraft saves the file anew, so its earlier revisions are not kept.", pageList(p["pages"], "page"), name)
	case "redact_apply":
		where := "every page"
		if _, ok := p["pages"]; ok {
			where = pageList(p["pages"], "page")
		}
		s = fmt.Sprintf("Apply the redaction marks on %s of %s: the marked content is removed for good and the file is saved anew.", where, name)
	case "text_replace":
		scope := "every match"
		if all, ok := p["all"].(bool); ok && !all {
			scope = "the first match"
		}
		s = fmt.Sprintf("Replace %q with %q (%s) in the page text of %s.", clip(str(p["find"]), 60), clip(str(p["replace"]), 60), scope, name)
	case "text_edit":
		what := "a paragraph"
		if n := num(p["paragraph"]); n > 0 {
			what = "paragraph " + strconv.Itoa(n)
		} else if n := num(p["line"]); n > 0 {
			what = "line " + strconv.Itoa(n)
		}
		s = fmt.Sprintf("Rewrite %s on page %d of %s.", what, num(p["page"]), name)
	case "comment_edit":
		s = fmt.Sprintf("Change %s in %s.", commentRef(p), name)
	case "comment_delete":
		s = fmt.Sprintf("Delete %s from %s.", commentRef(p), name)
	default:
		s = fmt.Sprintf("Run %s on %s.", t.Name, name)
	}
	return clip(s, craftagent.MaxSummaryBytes), nil
}

func str(v any) string { s, _ := v.(string); return s }

func num(v any) int {
	if f, ok := v.(float64); ok && f >= 1 && f < 1e9 {
		return int(f)
	}
	return 0
}

func pageList(v any, word string) string {
	list, _ := v.([]any)
	var pages []string
	for _, x := range list {
		if n := num(x); n > 0 {
			pages = append(pages, strconv.Itoa(n))
		}
		if len(pages) == 20 {
			pages = append(pages, "…")
			break
		}
	}
	switch len(pages) {
	case 0:
		return "the given " + word + "s"
	case 1:
		return word + " " + pages[0]
	}
	return word + "s " + strings.Join(pages, ", ")
}

func commentRef(p map[string]any) string {
	if page, index := num(p["page"]), num(p["index"]); page > 0 && index > 0 {
		return fmt.Sprintf("comment %d on page %d", index, page)
	}
	return "a comment"
}

// clip shortens s to at most n bytes on a rune boundary, ellipsis included.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	n -= len("…")
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
