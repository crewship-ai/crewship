package chatbridge

import (
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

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
		limit := fmt.Sprintf("%d s", seconds)
		if seconds >= 60 && seconds%60 == 0 {
			limit = fmt.Sprintf("%d min", seconds/60)
		}
		return "TIMEOUT", fmt.Sprintf("The agent exceeded its time limit (%s). Files saved so far are kept. Increase the limit in the agent settings.", limit), fields
	case orchestrator.RunOutputReader:
		return "FAILED", "The connection stopped while reading the agent’s response.", fields
	case orchestrator.RunOutputCanceled:
		return "FAILED", "Reading the agent’s response was canceled before the result was confirmed.", fields
	default:
		return "FAILED", "The agent exited before sending its final result.", fields
	}
}
