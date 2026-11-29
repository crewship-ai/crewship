package mooring

import (
	"encoding/json"
	"testing"
)

func TestHostedMCPReadProofSeparatesApplicationsAndRuns(t *testing.T) {
	word := NewHostedMCPReadProof("test-key", "wordcraft", "run-a", "page-a", "pin-a")
	other := []HostedMCPReadProof{
		NewHostedMCPReadProof("test-key", "gridcraft", "run-a", "page-a", "pin-a"),
		NewHostedMCPReadProof("test-key", "wordcraft", "run-b", "page-a", "pin-a"),
		NewHostedMCPReadProof("test-key", "wordcraft", "run-a", "page-b", "pin-a"),
	}
	receipt := word.Receipt(5)
	if v, ok := word.Verify(receipt); !ok || v != 5 {
		t.Fatalf("receipt rejected: %d, %v", v, ok)
	}
	for _, proof := range other {
		if _, ok := proof.Verify(receipt); ok || proof.Session() == word.Session() {
			t.Fatal("receipt or session accepted across a different scope")
		}
	}
	if numeric, text := word.Invocation(json.RawMessage("12")), word.Invocation(json.RawMessage(`"12"`)); numeric == "" || text == "" || numeric == text {
		t.Fatal("string and numeric invocations must be different stable identities")
	}
}
