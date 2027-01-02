package chatbridge

import (
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
)

// AgentLimitMessage tells a person that the agent was ended by its time limit.
func AgentLimitMessage(limit time.Duration) string {
	return fmt.Sprintf("The agent exceeded its time limit (%s). Files saved so far are kept. Increase the limit in the agent settings.", orchestrator.LimitText(limit))
}

// OutputEndMessage tells a person why an agent was ended for its output, or "".
func OutputEndMessage(reason string) string {
	switch reason {
	case orchestrator.RunOutputLimit:
		return fmt.Sprintf("The agent was stopped: it wrote more output than one run may keep (%d MB). What it wrote before that is kept, and so are its files. Ask it to write long results to a file, or split the task.", runoutput.DefaultLimit>>20)
	case orchestrator.RunOutputCapture:
		return "The agent was stopped because its output could not be recorded any more. What it wrote before that is kept. Check what it did before you send your message again."
	}
	return ""
}

// leftCommandNote follows the reason of an end that did not reach a command the
// agent had started.
const leftCommandNote = " A command it had started may still finish, with its effects."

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
	case orchestrator.RunOutputLimit, orchestrator.RunOutputCapture:
		return "FAILED", OutputEndMessage(err.Reason), fields
	case orchestrator.RunOutputReader:
		return "FAILED", "The connection stopped while reading the agent’s response.", fields
	case orchestrator.RunOutputCanceled:
		return "FAILED", "Reading the agent’s response was canceled before the result was confirmed.", fields
	default:
		return "FAILED", "The agent exited before sending its final result.", fields
	}
}
