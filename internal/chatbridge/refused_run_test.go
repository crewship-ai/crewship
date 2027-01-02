package chatbridge

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

// A refused run is told in words, is kept in the chat, which only a failure with
// metadata is, and does not send the person to try again.
func TestRefusedRunIsExplained(t *testing.T) {
	for code, cause := range map[string]error{"agent_busy": orchestrator.ErrAgentDetachedBusy, "earlier_runs_unreadable": orchestrator.ErrEarlierRunsUnreadable} {
		got, message, meta := classifyAdapterExecError(errors.Join(fmt.Errorf("%w: run run-secret", cause), provider.ErrExecNotStarted))
		if got != code || meta == nil || !strings.Contains(message, "was not started") {
			t.Errorf("%s: %q %q %v", code, got, message, meta)
		}
		for _, unwanted := range []string{"run-secret", "orchestrator:", "again"} {
			if strings.Contains(message, unwanted) {
				t.Errorf("%s: the person reads %q in %q", code, unwanted, message)
			}
		}
	}
}
