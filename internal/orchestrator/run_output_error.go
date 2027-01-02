package orchestrator

import (
	"context"
	"errors"
	"time"
)

const (
	RunOutputDeadline = "deadline_exceeded"
	RunOutputCanceled = "canceled"
	RunOutputReader   = "reader_error"
	RunOutputMissing  = "missing_envelope"

	RunDeadlineAgent  = "agent"
	RunDeadlineParent = "parent"
)

var errAgentDeadline = errors.New("agent execution limit reached")

// RunOutputError describes a stream that could not establish a complete
// result. FinishedAt is set only after the runtime is observed terminal.
type RunOutputError struct {
	Reason         string
	FinishedAt     time.Time
	ExitCode       *int
	DeadlineSource string
	Limit          time.Duration
}

// agentLimitError is the result of a run that its own time limit ended.
func agentLimitError(limit time.Duration) *RunOutputError {
	return &RunOutputError{Reason: RunOutputDeadline, DeadlineSource: RunDeadlineAgent, Limit: limit}
}

func (e *RunOutputError) Error() string {
	switch e.Reason {
	case RunOutputDeadline:
		return "agent execution deadline exceeded"
	case RunOutputCanceled:
		return "agent output canceled"
	case RunOutputReader:
		return "agent output could not be read"
	default:
		return "agent output is missing its final result"
	}
}

func chatOutputError(contextErr, contextCause, readerErr error, terminal, needsResult bool) *RunOutputError {
	if terminal {
		return nil
	}
	switch {
	case errors.Is(contextErr, context.DeadlineExceeded):
		source := RunDeadlineParent
		if errors.Is(contextCause, errAgentDeadline) {
			source = RunDeadlineAgent
		}
		return &RunOutputError{Reason: RunOutputDeadline, DeadlineSource: source}
	case errors.Is(contextErr, context.Canceled):
		return &RunOutputError{Reason: RunOutputCanceled}
	case readerErr != nil:
		return &RunOutputError{Reason: RunOutputReader}
	case needsResult:
		return &RunOutputError{Reason: RunOutputMissing}
	default:
		return nil
	}
}
