package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// gridCraftEntryRefusal is a write refused for a text that was meant as a
// value. why tells the agent what to send instead.
type gridCraftEntryRefusal struct{ why string }

func (e gridCraftEntryRefusal) Error() string { return "a text instead of a value" }

func (e gridCraftEntryRefusal) Unwrap() error {
	return craftNativeChatRefusal{reason: CraftSheetReasonInvalid}
}

// gridCraftEntries checks the texts of write_range and set_cell in the file
// that would be saved. Where that can't be told, the answer says so.
func gridCraftEntries(ctx context.Context, candidate []byte, call gridCraftMCPToolCall, address string) ([]string, error) {
	refusal, told, err := sheetedit.StoredEntries(ctx, candidate, gridCraftWrittenTexts(call, address))
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if err != nil {
		return []string{"whether a text was meant as a number or a date could not be checked"}, nil
	}
	if refusal != "" {
		return nil, gridCraftEntryRefusal{refusal}
	}
	return told, nil
}

// gridCraftDateRefusal is a better reason for a file refused because of a new
// cell format: a date the engine read with the month first brings one.
func gridCraftDateRefusal(call gridCraftMCPToolCall, address string, err error) string {
	var loss *craftsession.FidelityLossError
	var args struct {
		Parse *bool `json:"parse"`
	}
	if !errors.As(err, &loss) || json.Unmarshal(call.Arguments, &args) != nil || args.Parse != nil && !*args.Parse {
		return ""
	}
	return sheetedit.MonthFirst(gridCraftWrittenTexts(call, address))
}

func gridCraftWrittenTexts(call gridCraftMCPToolCall, address string) []sheetedit.Text {
	var args struct {
		Input  json.RawMessage     `json:"input"`
		Values [][]json.RawMessage `json:"values"`
	}
	i := strings.LastIndex(address, "!")
	if i < 0 || json.Unmarshal(call.Arguments, &args) != nil {
		return nil
	}
	switch call.Name {
	case "set_cell":
		args.Values = [][]json.RawMessage{{args.Input}}
	case "write_range":
	default:
		return nil
	}
	sheet, area := address[:i], address[i+1:]
	if len(sheet) > 1 && sheet[0] == '\'' && sheet[len(sheet)-1] == '\'' {
		sheet = strings.ReplaceAll(sheet[1:len(sheet)-1], "''", "'")
	}
	at, ok := sheetproof.ParseArea(strings.ReplaceAll(area, "$", ""))
	if !ok {
		return nil
	}
	var out []sheetedit.Text
	for r, row := range args.Values {
		for c, raw := range row {
			var text string
			if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &text) == nil {
				out = append(out, sheetedit.Text{Place: sheetproof.Place{Sheet: sheet, Col: at.Col1 + c, Row: at.Row1 + r}, Text: text})
			}
		}
	}
	return out
}
