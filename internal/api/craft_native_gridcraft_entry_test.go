package api

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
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
	loss := error(&craftsession.FidelityLossError{})
	for args, want := range map[string]bool{`{"cell":"C4","input":"5.6.2026"}`: true, `{"cell":"C4","input":"5.6.2026","parse":false}`: false, `{"cell":"C4","input":"23.12.2026"}`: false, `{"cell":"C4","input":"6.6.2026"}`: false, `{"cell":"C4","input":"Celkem"}`: false} {
		call := gridCraftMCPToolCall{Name: "set_cell", Arguments: json.RawMessage(args)}
		if got := gridCraftDateRefusal(call, "Data!C4", loss); (got != "") != want || want && !strings.Contains(got, "=DATE(2026,6,5)") {
			t.Errorf("%s: %q", args, got)
		}
		if got := gridCraftDateRefusal(call, "Data!C4", errors.New("other")); got != "" {
			t.Errorf("%s, another failure: %q", args, got)
		}
	}
	var refusal craftNativeChatRefusal
	if err := error(gridCraftEntryRefusal{"why"}); !errors.As(err, &refusal) || refusal.reason != CraftSheetReasonInvalid {
		t.Error("not refused as invalid")
	}
}
