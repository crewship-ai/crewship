package craftagent

import (
	"slices"
	"sort"
	"strings"
	"unicode"
)

// DefaultSearchLimit bounds a search answer so a catalog of hundreds of
// commands never lands in a prompt whole.
const DefaultSearchLimit = 12

// MaxSearchLimit is the most a caller may ask for.
const MaxSearchLimit = 50

// Compact is one search hit as the agent sees it: no schema, one line.
type Compact struct {
	Name     string `json:"name"`
	Access   Access `json:"access"`
	Class    Class  `json:"class"`
	Summary  string `json:"summary,omitempty"`
	Confirm  bool   `json:"confirm,omitempty"`
	Upstream string `json:"upstream,omitempty"`
}

func compactTool(t Tool) Compact {
	return Compact{Name: t.Name, Access: t.Access, Class: t.Class, Summary: summary(t.Description), Confirm: t.Confirm, Upstream: t.Upstream}
}

// SearchResult is the answer of craft_tools.
type SearchResult struct {
	App        string      `json:"app"`
	PageID     string      `json:"page_id"`
	Format     string      `json:"format"`
	Version    int64       `json:"version"`
	Handoff    HandoffMode `json:"handoff"`
	Write      bool        `json:"write"`
	Total      int         `json:"total"`
	NextOffset int         `json:"next_offset,omitempty"`
	Tools      []Compact   `json:"tools"`
	// Schemas holds the full input schema of each hit, only when the caller
	// asked for one tool by exact name (craft_tools --tool) or set schemas.
	Schemas map[string]any `json:"schemas,omitempty"`
	// Withheld counts declared tools not offered, by reason.
	Withheld map[string]int `json:"withheld,omitempty"`
	// Note says the search found nothing and the list is every tool of the
	// document instead, reads first.
	Note string `json:"note,omitempty"`
}

// NoHitsNote is the Note of a search that matched no tool.
const NoHitsNote = "No tool matched the search; showing available tools, reads first. Follow next_offset for more. Tool names and descriptions are English: search with English words (move, text, layer, insert)."

// WritesAddedNote is the Note of a search whose hits were all reads, for a
// session that may write: the write tools matching any word follow them.
const WritesAddedNote = "Every match only reads; the write tools that match any of your words follow. Ask for one with tool to get its schema."

// searchStop are words too common to name a tool.
var searchStop = map[string]bool{"the": true, "and": true, "for": true, "with": true, "into": true, "from": true, "one": true, "all": true}

// WritesMatchingAny lists the offered write tools whose name, class or
// description contains any word of query (three letters or more, no
// amounts), in catalog order, at most limit, skipping names in have.
func WritesMatchingAny(c Catalog, query string, limit int, have []Compact) []Compact {
	var words []string
	for _, w := range tokens(query) {
		if len([]rune(w)) >= 3 && !searchStop[w] && strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) >= 0 {
			words = append(words, w)
		}
	}
	var out []Compact
	for _, t := range c.Tools {
		if len(out) >= limit || len(words) == 0 {
			break
		}
		if t.Access != AccessWrite || slices.ContainsFunc(have, func(h Compact) bool { return h.Name == t.Name }) {
			continue
		}
		text := strings.Join(tokens(t.Name+" "+t.Upstream+" "+string(t.Class)+" "+t.Description), " ")
		if slices.ContainsFunc(words, func(w string) bool { return strings.Contains(text, w) }) {
			out = append(out, compactTool(t))
		}
	}
	return out
}

func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func summary(desc string) string {
	desc = strings.TrimSpace(desc)
	if i := strings.IndexAny(desc, ".\n"); i > 0 {
		desc = desc[:i]
	}
	if len(desc) > 140 {
		desc = desc[:137] + "..."
	}
	return desc
}

// Search ranks the catalog's offered tools against query: every query token
// must occur in the name, class or description; a hit in the name ranks
// first. An empty query lists reads, then writes, in catalog order. At most
// limit hits, and the number of all hits.
func Search(c Catalog, query string, limit int) ([]Compact, int) {
	hits := rankedTools(c, query)
	return hits[:min(pageLimit(limit), len(hits))], len(hits)
}

func pageLimit(limit int) int {
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	return limit
}

// Rank once before paging so suggestions do not change between pages.
func rankedTools(c Catalog, query string) []Compact {
	// Amounts ("20 cm", "200") say how far, not which tool: a number never
	// occurs in a description, so it would turn every search into no hit.
	q := slices.DeleteFunc(tokens(query), func(w string) bool {
		return strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) < 0
	})
	type hit struct {
		t     Tool
		score int
		order int
	}
	var hits []hit
	for i, t := range c.Tools {
		name := strings.Join(tokens(t.Name+" "+t.Upstream), " ")
		rest := strings.Join(tokens(string(t.Class)+" "+string(t.Access)+" "+t.Description), " ")
		score := 0
		ok := true
		for _, w := range q {
			switch {
			case strings.Contains(name, w):
				score += 3
			case strings.Contains(rest, w):
				score++
			default:
				ok = false
			}
		}
		if ok {
			if len(q) != 0 && t.Name == startOf[c.App].first {
				score += 2
			}
			hits = append(hits, hit{t, score, i})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if (hits[i].t.Access == AccessRead) != (hits[j].t.Access == AccessRead) {
			return hits[i].t.Access == AccessRead
		}
		return hits[i].order < hits[j].order
	})
	out := make([]Compact, 0, len(hits))
	for _, h := range hits {
		out = append(out, compactTool(h.t))
	}
	return out
}
