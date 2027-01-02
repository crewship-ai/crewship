package orchestrator

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/ws"
)

// stopRequestKept outlives everything that may still ask about a run. A run's
// token is refused once the run has ended.
const stopRequestKept = 24 * time.Hour

// runStopRequests remembers which runs a person asked to stop, from the moment
// of the request. The journal learns about a stop only after the process has
// ended, and the process may be waiting for the very work that has to stop.
type runStopRequests struct {
	mu   sync.Mutex
	runs map[string]*runStopRequest
}

type runStopRequest struct {
	asked     chan struct{} // closed by the request
	done      bool
	since     time.Time
	delivered bool          // the CLI took a stop signal
	looked    chan struct{} // closed after the look for what it left behind, see admitLeftovers
	left      bool          // it is gone, a command it had started is not
	gone      bool          // the end of its process is proven, or it never had one
	routines  int           // that end with it, see FollowStop
	state     string        // what became of the last stop, see RunStopState
}

func (s *runStopRequests) entry(runID string) *runStopRequest {
	now := time.Now()
	if r := s.runs[runID]; r != nil {
		r.since = now
		return r
	}
	for id, r := range s.runs {
		if r.routines == 0 && now.Sub(r.since) > stopRequestKept {
			delete(s.runs, id)
		}
	}
	if s.runs == nil {
		s.runs = map[string]*runStopRequest{}
	}
	r := &runStopRequest{asked: make(chan struct{}), since: now}
	s.runs[runID] = r
	return r
}

func (s *runStopRequests) request(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.entry(runID); !r.done {
		r.done = true
		close(r.asked)
	}
}

// RunStopRequested returns a channel that is closed as soon as a person asks to
// stop the run, also when they already have. A run that ends by itself, or with
// the server, never closes it.
func (o *Orchestrator) RunStopRequested(runID string) <-chan struct{} {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	return o.stopRequests.entry(runID).asked
}

func (o *Orchestrator) stopAsked(runID string) bool {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	r := o.stopRequests.runs[runID]
	return r != nil && r.done
}

// noteStopRequest records a chat's explicit stop while the run is live.
func (o *Orchestrator) noteStopRequest(ctx context.Context, runID string) (release func() bool) {
	ws.OnStopRequest(ctx, func() (bool, error) {
		stored, err := o.storeStopRequest(runID, ChatStopOrigin)
		if err == nil {
			o.stopRequests.request(runID)
		}
		return stored, err
	})
	return context.AfterFunc(ctx, func() {
		if errors.Is(context.Cause(ctx), ws.ErrExplicitStopRequested) {
			// The routines end with the request. A server that dies in between
			// must find it, or it would run their steps once more.
			o.noteStopRecorded(runID, ChatStopOrigin)
			o.stopRequests.request(runID)
		}
	})
}

// What became of a stop that did not end the run for certain.
const (
	StopStateRefused     = "refused"     // the agent goes on working
	StopStateUnsupported = "unsupported" // so it does, and no way to end it is verified
	StopStateUnconfirmed = "unconfirmed" // nobody can say whether it does
)

func (o *Orchestrator) noteCommandsLeft(runID string) {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	o.stopRequests.entry(runID).left = true
}

// StopLeftCommands reports that a stopped run's agent is gone while a command it
// had started could not be ended and may still finish, with its effects.
func (o *Orchestrator) StopLeftCommands(runID string) bool {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	r := o.stopRequests.runs[runID]
	return r != nil && r.left
}

func (o *Orchestrator) noteStopState(runID, state string) {
	o.stopRequests.mu.Lock()
	o.stopRequests.entry(runID).state = state
	o.stopRequests.mu.Unlock()
	o.updateStopRequest(runID, func(r *RunState) {
		if r.StopRequest != nil {
			r.StopRequest.State = state
		}
	})
}

// RunStopState says what became of the last stop of a run that is still held,
// or "" when nobody asked for one. A stop that a restart cut off is unconfirmed.
func (o *Orchestrator) RunStopState(runID string) string {
	o.stopRequests.mu.Lock()
	state := ""
	if r := o.stopRequests.runs[runID]; r != nil {
		state = r.state
	}
	o.stopRequests.mu.Unlock()
	if _, owned := o.agentRuns.Load(runID); state != "" || owned {
		return state
	}
	return o.recordedStopState(runID)
}

func stopStateOf(err error) string {
	if errors.Is(err, ErrStopUnsupported) {
		return StopStateUnsupported
	}
	if errors.Is(err, ErrStopRefused) {
		return StopStateRefused
	}
	return StopStateUnconfirmed
}
