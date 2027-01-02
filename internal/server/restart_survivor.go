package server

import (
	"context"
	"time"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// A survivor is a chat's run that an earlier server started and whose agent was
// found at work after the restart. It only words what the chat says. It is no
// proof for anything else: the record it is found by lies in the container.
type survivor struct {
	working   bool // the last look found it
	protected bool // it began with its output collected apart from the server
}

// noteSurvivor keeps what the last look for run found. Anything but a found
// process, also a runtime that does not answer, takes the claim back. Pages that
// are open hear of a change.
func (s *Server) noteSurvivor(run orchestrator.RunState, working bool) {
	if run.ChatID == "" || run.ID == "" {
		return
	}
	s.survivorsMu.Lock()
	old, known := s.survivors[run.ID]
	if !known && !working {
		s.survivorsMu.Unlock()
		return
	}
	if s.survivors == nil {
		s.survivors = make(map[string]survivor)
	}
	s.survivors[run.ID] = survivor{working: working, protected: run.Output != nil}
	s.survivorsMu.Unlock()
	if old.working != working && s.wsHub != nil {
		s.wsHub.PublishRunState(run.ChatID)
	}
}

// forgetSurvivor drops what is known of runID and reports whether its agent had
// been found at work after the restart.
func (s *Server) forgetSurvivor(runID string) bool {
	s.survivorsMu.Lock()
	defer s.survivorsMu.Unlock()
	_, known := s.survivors[runID]
	delete(s.survivors, runID)
	return known
}

// survivedRestart is the chatrunstate.State.SurvivedRestart of runID.
func (s *Server) survivedRestart(runID string) string {
	s.survivorsMu.Lock()
	defer s.survivorsMu.Unlock()
	switch run := s.survivors[runID]; {
	case !run.working:
		return ""
	case run.protected:
		return chatrunstate.SurvivedReplyUnknown
	default:
		return chatrunstate.SurvivedReplyLost
	}
}

// lookForProtectedSurvivor looks for the agent of a chat's run that began with
// its output collected apart from the server. Recovery itself waits for that output only.
func (s *Server) lookForProtectedSurvivor(ctx context.Context, run orchestrator.RunState) {
	if run.ChatID == "" || run.Output == nil || s.orchestrator == nil {
		return
	}
	working := false
	if run.Status == "running" && run.Output.RetainedResult == nil {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		works, err := s.orchestrator.ProtectedAgentWorks(probe, run)
		cancel()
		working = works && err == nil
	}
	s.noteSurvivor(run, working)
}
