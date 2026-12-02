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
	// so a text may name a write only under a condition ("if write_range is
	// offered").
	ConditionalWrites bool
	// Forbidden tools may be named only in a prohibition ("never call X").
	Forbidden []string
	// Order is the tool sequence for one requested change. A text names
	// every step, and in this order.
	Order []string
	// Required are the arguments a write on this path must carry. A text
	// that tells the agent to write names each of them.
	Required []string
}

// The Sheet paths a run can take (#5317, #5597, #5696).
var (
	SheetChatCraftTools = SheetPath{
		Name:     "chat attachment with craft_sheet tools",
		Tools:    []string{"craft_sheet_read", "craft_sheet_acquire", "craft_sheet_renew", "craft_sheet_apply", "craft_sheet_propose", "craft_sheet_release"},
		Writes:   []string{"craft_sheet_apply", "craft_sheet_propose"},
		Order:    []string{"craft_sheet_read", "craft_sheet_acquire", "craft_sheet_apply", "craft_sheet_release"},
		Required: []string{"params.sheet"},
	}
	SheetChatGridCraft = SheetPath{
		Name:              "chat attachment with GridCraft MCP",
		Tools:             []string{"inspect_workbook", "read_range", "get_cell", "list_commands", "list_functions", "evaluate_formula", "write_range", "set_cell", "clear_range"},
		Writes:            []string{"write_range", "set_cell", "clear_range"},
		ConditionalWrites: true,
		Order:             []string{"inspect_workbook", "read_range", "write_range"},
		Required:          []string{"read_receipt"},
	}
	SheetNativeApply = SheetPath{
		Name:     "confirmed native task in apply mode",
		Tools:    []string{"craft_read", "craft_acquire", "craft_renew", "craft_apply", "craft_propose", "craft_release"},
		Writes:   []string{"craft_apply", "craft_propose"},
		Order:    []string{"craft_acquire", "craft_read", "craft_apply", "craft_release"},
		Required: []string{"base_version"},
	}
	SheetNativePropose = SheetPath{
		Name:      "confirmed native task in propose mode",
		Tools:     []string{"craft_read", "craft_acquire", "craft_renew", "craft_apply", "craft_propose", "craft_release"},
		Writes:    []string{"craft_propose"},
		Forbidden: []string{"craft_apply"},
		Order:     []string{"craft_read", "craft_propose"},
		Required:  []string{"base_version"},
	}
)

// SheetPaths lists every path.
var SheetPaths = []SheetPath{SheetChatCraftTools, SheetChatGridCraft, SheetNativeApply, SheetNativePropose}

var (
	sheetToolToken  = regexp.MustCompile("[a-z]+(?:_[a-z]+)+")
	sentenceBreak   = regexp.MustCompile(`[.!?;:](?:\s+|$)|\n\s*\n|\n\s*(?:[-*]|\d+\.)\s`)
	prohibitionLead = regexp.MustCompile(`(?:never|not)\s+(?:call|use|send|run)\s+` + "`?$")
)

// knownSheetTools is every tool any path offers; a text that names one
// outside the path it addresses would send the agent to a tool its run
// does not have.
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

type toolMention struct {
	tool        string
	offset      int
	prohibited  bool
	conditional bool
}

func sheetMentions(text string) []toolMention {
	known := knownSheetTools()
	var out []toolMention
	start := 0
	bounds := sentenceBreak.FindAllStringIndex(text, -1)
	bounds = append(bounds, []int{len(text), len(text)})
	for _, b := range bounds {
		sentence := text[start:b[1]]
		lower := strings.ToLower(sentence)
		conditional := strings.Contains(lower, "offer") && (strings.Contains(lower, "if ") || strings.Contains(lower, "when ") || strings.Contains(lower, "unless "))
		for _, loc := range sheetToolToken.FindAllStringIndex(sentence, -1) {
			name := sentence[loc[0]:loc[1]]
			if !slices.Contains(known, name) {
				continue
			}
			out = append(out, toolMention{
				tool:        name,
				offset:      start + loc[0],
				prohibited:  prohibitionLead.MatchString(strings.ToLower(sentence[:loc[0]])),
				conditional: conditional,
			})
		}
		start = b[1]
	}
	return out
}

// Check reports every way text misleads an agent on path p: a tool the path
// does not offer, a forbidden or unconditional unavailable write, a missing
// or misordered step, or a write without its required arguments. A
// prohibition ("never call craft_apply") is not a direction to use a tool.
func (p SheetPath) Check(text string) []string {
	var problems []string
	first := map[string]int{}
	writes := false
	for _, m := range sheetMentions(text) {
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
			writes = true
			if p.ConditionalWrites && !m.conditional {
				problems = append(problems, fmt.Sprintf("directs %s without the condition that it is offered", m.tool))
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
	if writes {
		for _, arg := range p.Required {
			if !strings.Contains(text, arg) {
				problems = append(problems, fmt.Sprintf("tells the agent to write without %s", arg))
			}
		}
	}
	return problems
}
