package api

import (
	"encoding/json"
	"strings"
	"testing"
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
