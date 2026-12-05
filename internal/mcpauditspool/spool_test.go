package mcpauditspool

import (
	"encoding/json"
	"testing"
)

func TestPending_SkipsAckedAndTornLinesInOrder(t *testing.T) {
	spool := `{"rec":{"event_id":"a","phase":"intent"}}
{"rec":{"event_id":"a","phase":"result"}}
{"ack":"a/intent"}
not json
{"rec":{"phase":"intent"}}
{"rec":{"event_id":"b","phase":"intent"}}
{"rec":{"event_id":"c","pha`
	var got []string
	for _, raw := range Pending([]byte(spool)) {
		var r struct {
			EventID string `json:"event_id"`
			Phase   string `json:"phase"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		got = append(got, r.EventID+"/"+r.Phase)
	}
	if len(got) != 2 || got[0] != "a/result" || got[1] != "b/intent" {
		t.Fatalf("pending = %v, want [a/result b/intent]", got)
	}
	if Pending(nil) != nil {
		t.Fatal("empty spool has pending records")
	}
}

func TestPath_DefaultsAndSanitises(t *testing.T) {
	if got := Path("", "crew/../x"); got != DefaultStateDir+"/mcp-gateway-audit.crew____x.jsonl" {
		t.Fatalf("Path = %q", got)
	}
}
