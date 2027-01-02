package orchestrator

import (
	"errors"
	"fmt"
	"testing"
)

// The provider's status rides on the in-band error, so the chat can explain
// a rejected credential without parsing the CLI's prose.
func TestInBandFailureCarriesProviderStatus(t *testing.T) {
	var f inBandFailure
	f.record("error", "Invalid API key · Fix external API key", 1, "api_error", 401)
	err := fmt.Errorf("run agent: %w", f.Err())
	if !errors.Is(err, ErrAgentInBandFailure) {
		t.Fatal("the error lost its in-band identity")
	}
	if got := InBandFailureStatus(err); got != 401 {
		t.Fatalf("status = %d, want 401", got)
	}
	if got := InBandFailureStatus(errors.New("exit 1")); got != 0 {
		t.Fatalf("a plain error reports status %d", got)
	}
}
