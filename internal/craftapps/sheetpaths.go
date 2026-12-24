package craftapps

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// SheetPath is one way the host lets an agent run reach a Sheet. The host
// selects the path for a run from the attachment, the run flags and a
// confirmed task with its mode; the offered tools, their schemas and the
// server checks follow from that choice. Every text that tells an agent how
// to work on a Sheet (the host's run prompt, the sheet kind guide and the
// bundled Sheet skills) must explain the path it addresses in these terms.
// Tests in the packages that own those texts and tool catalogs hold them to
// this table; it grants and selects nothing at run time.
type SheetPath struct {
	Name string
	// Tools is the path's complete tool catalog.
	Tools []string
	// Writes are the tools that change the Sheet or record a proposal.
	Writes []string
	// ConditionalWrites means a run on this path may offer no write tool,
	// so a text names each write only under the condition that it is offered
	// ("if write_range is offered").
	ConditionalWrites bool
	// Forbidden tools may be named only in a prohibition ("never call X").
	Forbidden []string
	// Order is the tool sequence for one requested change. A text names
	// every step, and in this order.
	Order []string
	// Required maps a write to the arguments it must carry. Wherever a text
	// directs that write, the same sentence names each argument, or a
	// sentence about every write does.
	Required map[string][]string
}

// The Sheet paths a run can take (#5317, #5597, #5696).
var (
	SheetChatCraftTools = SheetPath{
		Name:     "chat attachment with craft_sheet tools",
		Tools:    []string{"craft_sheet_read", "craft_sheet_acquire", "craft_sheet_renew", "craft_sheet_apply", "craft_sheet_propose", "craft_sheet_release"},
		Writes:   []string{"craft_sheet_apply", "craft_sheet_propose"},
		Order:    []string{"craft_sheet_read", "craft_sheet_acquire", "craft_sheet_apply", "craft_sheet_release"},
		Required: map[string][]string{"craft_sheet_apply": {"params.sheet"}},
	}
	SheetChatGridCraft = SheetPath{
		Name:              "chat attachment with GridCraft MCP",
		Tools:             []string{"inspect_workbook", "read_range", "get_cell", "list_commands", "list_functions", "evaluate_formula", "write_range", "set_cell", "clear_range", "replace_in_range"},
		Writes:            []string{"write_range", "set_cell", "clear_range", "replace_in_range"},
		ConditionalWrites: true,
		Order:             []string{"inspect_workbook", "read_range", "write_range"},
		Required:          map[string][]string{"write_range": {"read_receipt"}, "set_cell": {"read_receipt"}, "clear_range": {"read_receipt"}, "replace_in_range": {"read_receipt"}},
	}
	SheetNativeApply = SheetPath{
		Name:     "confirmed native task in apply mode",
		Tools:    []string{"craft_read", "craft_acquire", "craft_renew", "craft_apply", "craft_propose", "craft_release"},
		Writes:   []string{"craft_apply", "craft_propose"},
		Order:    []string{"craft_acquire", "craft_read", "craft_apply", "craft_release"},
		Required: map[string][]string{"craft_apply": {"base_version"}, "craft_propose": {"base_version"}},
	}
	SheetNativePropose = SheetPath{
		Name:      "confirmed native task in propose mode",
		Tools:     []string{"craft_read", "craft_acquire", "craft_renew", "craft_apply", "craft_propose", "craft_release"},
		Writes:    []string{"craft_propose"},
		Forbidden: []string{"craft_apply"},
		Order:     []string{"craft_read", "craft_propose"},
		Required:  map[string][]string{"craft_propose": {"base_version"}},
	}
)

// SheetPaths lists every path.
var SheetPaths = []SheetPath{SheetChatCraftTools, SheetChatGridCraft, SheetNativeApply, SheetNativePropose}

var (
	identifierToken = regexp.MustCompile("[a-z]+(?:_[a-z]+)+")
	sentenceBreak   = regexp.MustCompile(`[.!?;:](?:\s+|$)|\n\s*\n|\n\s*(?:[-*]|\d+\.)\s`)
	prohibitionLead = regexp.MustCompile(`(?:never|not)\s+(?:call|use|send|run)\s+` + "`?$")
	negatedLead     = regexp.MustCompile(`\b(?:never|not|without|omit|no)\b[^,]*$`)
	everyWrite      = regexp.MustCompile(`\b(?:every|each)\s+write\b`)
	// toolLike is an identifier shaped as a Sheet tool name; one that no
	// path offers would send the agent to a tool that does not exist.
	toolLike = regexp.MustCompile(`^(?:craft_[a-z_]+|[a-z]+_(?:range|cell|workbook|sheet|commands|functions|formula))$`)
)

// knownSheetTools is every tool any path offers.
func knownSheetTools() []string {
	var all []string
	for _, p := range SheetPaths {
		for _, t := range p.Tools {
			if !slices.Contains(all, t) {
				all = append(all, t)
			}
		}
	}
	return all
}

type sentence struct {
	text   string
	offset int
}

func sentences(text string) []sentence {
	var out []sentence
	start := 0
	for _, b := range append(sentenceBreak.FindAllStringIndex(text, -1), []int{len(text), len(text)}) {
		out = append(out, sentence{text[start:b[1]], start})
		start = b[1]
	}
	return out
}

type toolMention struct {
	tool        string
	offset      int
	sentence    string
	prohibited  bool
	conditional bool
}

// offeredCondition reports whether the sentence names tool inside a clause
// that makes its use depend on the tool being offered: "if write_range or
// set_cell is offered", "when clear_range is offered", "use set_cell when
// offered".
func offeredCondition(sentence, tool string) bool {
	q := regexp.QuoteMeta(tool)
	before := regexp.MustCompile(`(?i)\b(?:if|when|unless)\b[^.;]*` + "`?" + q + "`?" + `[^.;]*\boffer`)
	after := regexp.MustCompile("`?" + q + "`?" + `[^.;,]*\b(?:if|when)\s+(?:it is\s+)?offered`)
	return before.MatchString(sentence) || after.MatchString(sentence)
}

func sheetMentions(text string) (mentions []toolMention, unknown []string) {
	known := knownSheetTools()
	for _, s := range sentences(text) {
		for _, loc := range identifierToken.FindAllStringIndex(s.text, -1) {
			name := s.text[loc[0]:loc[1]]
			if !slices.Contains(known, name) {
				// craft_create makes another document, whichever path changes this Sheet.
				if name != "craft_sheet" && name != "craft_create" && toolLike.MatchString(name) && !slices.Contains(unknown, name) {
					unknown = append(unknown, name)
				}
				continue
			}
			mentions = append(mentions, toolMention{
				tool:        name,
				offset:      s.offset + loc[0],
				sentence:    s.text,
				prohibited:  prohibitionLead.MatchString(strings.ToLower(s.text[:loc[0]])),
				conditional: offeredCondition(s.text, name),
			})
		}
	}
	return mentions, unknown
}

// carries reports whether sentence names arg without negating it.
func carries(sentence, arg string) bool {
	for at := 0; ; {
		i := strings.Index(sentence[at:], arg)
		if i < 0 {
			return false
		}
		i += at
		if !negatedLead.MatchString(strings.ToLower(sentence[:i])) {
			return true
		}
		at = i + len(arg)
	}
}

// Directions lists the path's tools a text tells the agent to use,
// split into those directed unconditionally and those directed only when
// offered. Prohibitions are not directions.
func (p SheetPath) Directions(text string) (unconditional, conditional []string) {
	mentions, _ := sheetMentions(text)
	for _, m := range mentions {
		if m.prohibited || !slices.Contains(p.Tools, m.tool) {
			continue
		}
		list := &unconditional
		if m.conditional {
			list = &conditional
		}
		if !slices.Contains(*list, m.tool) {
			*list = append(*list, m.tool)
		}
	}
	return unconditional, conditional
}

// Check reports every way text misleads an agent on path p: a tool the path
// does not offer or that does not exist, a forbidden write, a write that may
// be absent named without the condition that it is offered, a missing or
// misordered step, or a write whose required argument is missing or negated
// where it is directed. A prohibition ("never call craft_apply") is not a
// direction to use a tool.
func (p SheetPath) Check(text string) []string {
	var problems []string
	mentions, unknown := sheetMentions(text)
	for _, name := range unknown {
		problems = append(problems, fmt.Sprintf("names %s, which no Sheet path offers", name))
	}
	global := map[string]bool{}
	for _, s := range sentences(text) {
		if everyWrite.MatchString(strings.ToLower(s.text)) {
			for _, args := range p.Required {
				for _, arg := range args {
					if carries(s.text, arg) {
						global[arg] = true
					}
				}
			}
		}
	}
	first := map[string]int{}
	for _, m := range mentions {
		if m.prohibited {
			continue
		}
		if !slices.Contains(p.Tools, m.tool) {
			problems = append(problems, fmt.Sprintf("names %s, which the %s does not offer", m.tool, p.Name))
			continue
		}
		if slices.Contains(p.Forbidden, m.tool) {
			problems = append(problems, fmt.Sprintf("directs %s, which the %s forbids", m.tool, p.Name))
			continue
		}
		if slices.Contains(p.Writes, m.tool) {
			if p.ConditionalWrites && !m.conditional {
				problems = append(problems, fmt.Sprintf("directs %s without the condition that it is offered", m.tool))
			}
			for _, arg := range p.Required[m.tool] {
				if !global[arg] && !carries(m.sentence, arg) {
					problems = append(problems, fmt.Sprintf("directs %s without %s in %q", m.tool, arg, strings.TrimSpace(m.sentence)))
				}
			}
		}
		if _, seen := first[m.tool]; !seen {
			first[m.tool] = m.offset
		}
	}
	last, lastTool := -1, ""
	for _, step := range p.Order {
		at, ok := first[step]
		if !ok {
			problems = append(problems, fmt.Sprintf("does not name step %s", step))
			continue
		}
		if at < last {
			problems = append(problems, fmt.Sprintf("names %s before %s", step, lastTool))
		}
		last, lastTool = at, step
	}
	return problems
}
