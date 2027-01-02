package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/runoutput"
)

const (
	RunOutputDeadline = "deadline_exceeded"
	RunOutputCanceled = "canceled"
	RunOutputReader   = "reader_error"
	RunOutputMissing  = "missing_envelope"
	RunOutputLimit    = "output_limit" // more output than one run may keep
	RunOutputCapture  = "output_error" // the output could not be recorded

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

// NoRunEnd is the recorded end of a run without a time limit. A record needs a
// moment to compare with; this one never comes.
var NoRunEnd = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// RunLimit is the time limit of an agent with that setting. 0 means none: the
// agent works until it is done or somebody stops it.
func RunLimit(timeoutSecs int) time.Duration {
	if timeoutSecs <= 0 {
		return 0
	}
	return time.Duration(timeoutSecs) * time.Second
}

// runEndsAt is when a run that starts now has to end, NoRunEnd without a limit.
func runEndsAt(timeoutSecs int) time.Time {
	if limit := RunLimit(timeoutSecs); limit > 0 {
		return time.Now().Add(limit)
	}
	return NoRunEnd
}

// withRunLimit ends ctx at the run's own time limit, if it has one.
func withRunLimit(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeoutCause(ctx, limit, errAgentDeadline)
}

// LimitText names a time limit for a person.
func LimitText(limit time.Duration) string {
	seconds := int(limit / time.Second)
	if seconds >= 60 && seconds%60 == 0 {
		return fmt.Sprintf("%d min", seconds/60)
	}
	return fmt.Sprintf("%d s", seconds)
}

func (e *RunOutputError) Error() string {
	switch e.Reason {
	case RunOutputDeadline:
		if e.Limit > 0 {
			return "agent execution deadline exceeded (limit " + LimitText(e.Limit) + ")"
		}
		return "agent execution deadline exceeded"
	case RunOutputCanceled:
		return "agent output canceled"
	case RunOutputReader:
		return "agent output could not be read"
	case RunOutputLimit:
		return fmt.Sprintf("agent output exceeded the limit of one run (%d MB)", runoutput.DefaultLimit>>20)
	case RunOutputCapture:
		return "agent output could not be recorded"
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
