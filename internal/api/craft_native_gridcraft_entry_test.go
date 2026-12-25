package api

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestGridCraftWrittenTexts(t *testing.T) {
	got := gridCraftWrittenTexts(gridCraftMCPToolCall{Name: "write_range", Arguments: json.RawMessage(`{"range":"B2","values":[["1,5",2,null],[null,"100 Kč","=A1"]]}`)}, "'It''s'!$B$2:$D$3")
	if len(got) != 3 || got[0].Place.String() != "'It''s'!B2" || got[0].Text != "1,5" || got[1].Place.String() != "'It''s'!C3" || got[2].Text != "=A1" {
		t.Errorf("%+v", got)
	}
	if got := gridCraftWrittenTexts(gridCraftMCPToolCall{Name: "set_cell", Arguments: json.RawMessage(`{"cell":"C4","input":"5.6.2026"}`)}, "Data!C4"); len(got) != 1 || got[0].Row != 4 || got[0].Col != 3 || got[0].Sheet != "Data" {
		t.Errorf("%+v", got)
	}
	if got := gridCraftWrittenTexts(gridCraftMCPToolCall{Name: "clear_range", Arguments: json.RawMessage(`{"range":"C4"}`)}, "Data!C4"); got != nil {
		t.Errorf("%+v", got)
	}
	var refusal craftNativeChatRefusal
	if err := error(gridCraftEntryRefusal{"why"}); !errors.As(err, &refusal) || refusal.reason != CraftSheetReasonInvalid {
		t.Error("not refused as invalid")
	}
}
