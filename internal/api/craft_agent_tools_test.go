package api

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// Every reason the GridCraft host can give maps onto a contract reason, and
// the ones the agent must act on keep their meaning.
func TestGridCraftAgentRefusalMapping(t *testing.T) {
	for host, want := range map[string]string{
		gridCraftMCPStaleVersion:          craftagent.ReasonVersionMoved,
		CraftSheetReasonHolderHuman:       craftagent.ReasonHolderHuman,
		CraftSheetReasonFidelityLoss:      craftagent.ReasonLostFidelity,
		CraftSheetReasonConsentStale:      craftagent.ReasonConsentStale,
		gridCraftMCPCapabilityUnavailable: craftagent.ReasonNotSavable,
		CraftSheetReasonNotAttached:       craftagent.ReasonNotBound,
		gridCraftMCPPending:               craftagent.ReasonInFlight,
		"something new":                   craftagent.ReasonEngine,
	} {
		r := gridCraftAgentRefusal(host)
		if r.Reason != want || r.Retry == "" {
			t.Errorf("%s: %+v, want %s", host, r, want)
		}
		if d, _ := r.Detail.(map[string]string); d["host_reason"] != host {
			t.Errorf("%s: detail %v", host, r.Detail)
		}
	}
}

// The adapter's calls pass the host's own GridCraft parameter checks.
func TestGridCraftAgentCallUsesHostChecks(t *testing.T) {
	if _, r := gridCraftAgentCall(craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"cell":"A1","input":1}`)}); r != nil {
		t.Fatalf("valid call refused: %+v", r)
	}
	if _, r := gridCraftAgentCall(craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"cell":"A1","input":1,"window":"other"}`)}); r == nil || r.Reason != craftagent.ReasonInvalid {
		t.Fatalf("foreign window: %+v", r)
	}
	if _, r := gridCraftAgentCall(craftagent.Call{Tool: "execute_command", Params: json.RawMessage(`{"command":"file.save"}`)}); r == nil || r.Reason != craftagent.ReasonNotSavable {
		t.Fatalf("desktop command: %+v", r)
	}
	if isErr, text := gridCraftAgentReplyText(gridCraftMCPWriteReply(true, map[string]string{"reason": "busy"})); !isErr || text != `{"reason":"busy"}` {
		t.Fatalf("reply %v %s", isErr, text)
	}
}
