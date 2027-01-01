package chatbridge

import (
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// AgentLimitMessage tells a person that the agent was ended by its time limit.
func AgentLimitMessage(limit time.Duration) string {
	return fmt.Sprintf("The agent exceeded its time limit (%s). Files saved so far are kept. Increase the limit in the agent settings.", orchestrator.LimitText(limit))
}

func chatOutputFailure(err *orchestrator.RunOutputError) (status string, message string, fields map[string]any) {
	fields = map[string]any{"code": err.Reason, "reason": err.Reason}
	switch err.Reason {
	case orchestrator.RunOutputDeadline:
		fields["deadline_source"] = err.DeadlineSource
		if err.DeadlineSource == orchestrator.RunDeadlineParent {
			return "TIMEOUT", "The request reached its time limit.", fields
		}
		seconds := int(err.Limit / time.Second)
		fields["timeout_seconds"] = seconds
		return "TIMEOUT", AgentLimitMessage(err.Limit), fields
	case orchestrator.RunOutputReader:
		return "FAILED", "The connection stopped while reading the agent’s response.", fields
	case orchestrator.RunOutputCanceled:
		return "FAILED", "Reading the agent’s response was canceled before the result was confirmed.", fields
	default:
		return "FAILED", "The agent exited before sending its final result.", fields
	}
}
