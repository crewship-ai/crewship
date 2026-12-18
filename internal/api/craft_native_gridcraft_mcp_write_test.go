package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestGridCraftMCPWritePlanChecksExactFootprintAndInputs(t *testing.T) {
	call := gridCraftMCPToolCall{Name: "write_range", Arguments: json.RawMessage(`{"range":"'Data'!B8","values":[["=E8"],["=E9"]]}`)}
	const plan = `{"command":"range.setValues","params":{"sheet":"Data","range":"B8:B9","values":[["=E8"],["=E9"]]},"footprint":{"sheet":"Data","range":"B8:B9"}}`
	got, err := verifyGridCraftMCPPlan(call, "Other", json.RawMessage(plan))
	if err != nil || got.address != "'Data'!B8:B9" {
		t.Fatalf("plan: %+v, %v", got, err)
	}
	for _, tampered := range []string{
		strings.Replace(plan, `"params":{"sheet":"Data"`, `"params":{"sheet":"Other"`, 1),
		strings.Replace(plan, `"footprint":{"sheet":"Data","range":"B8:B9"`, `"footprint":{"sheet":"Data","range":"B8:B10"`, 1),
		strings.Replace(plan, "=E9", "=F9", 1),
	} {
		if _, err := verifyGridCraftMCPPlan(call, "Data", json.RawMessage(tampered)); err == nil {
			t.Fatal("accepted a different worker plan")
		}
	}
}

func TestGridCraftMCPClearPlanUsesBoundedContentsOnly(t *testing.T) {
	call := gridCraftMCPToolCall{Name: "clear_range", Arguments: json.RawMessage(`{"range":"'Data'!B8:B9"}`)}
	const plan = `{"command":"edit.clearContents","params":{"sheet":"Data","range":"B8:B9"},"footprint":{"sheet":"Data","range":"B8:B9"}}`
	got, err := verifyGridCraftMCPPlan(call, "Other", json.RawMessage(plan))
	if err != nil || got.address != "'Data'!B8:B9" || !strings.Contains(string(got.commands), `"command":"range.clear"`) {
		t.Fatalf("clear plan: %+v, %v", got, err)
	}
	for _, bad := range []string{
		strings.Replace(plan, "edit.clearContents", "edit.clearAll", 1),
		strings.ReplaceAll(plan, "B8:B9", "B8:B10"),
		strings.Replace(plan, `"params":{"sheet"`, `"params":{"extra":true,"sheet"`, 1),
	} {
		if _, err := verifyGridCraftMCPPlan(call, "Data", json.RawMessage(bad)); err == nil {
			t.Fatal("accepted a substituted clear plan")
		}
	}
}

func TestGridCraftMCPPublicationRefusals(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errCraftNativeAgentDenied, CraftSheetReasonNotAttached},
		{mooring.ErrEditLeaseDenied, CraftSheetReasonNotAttached},
		{artifacts.ErrVersionQuota, CraftSheetReasonTooLarge},
		{ErrCraftNativeAgentEngine, CraftSheetReasonEngineFailed},
	} {
		got, parts := gridCraftMCPWriteReason(fmt.Errorf("private detail: %w", tc.err))
		if got != tc.want || len(parts) != 0 {
			t.Errorf("%v mapped to %q, want %q", tc.err, got, tc.want)
		}
	}
}
