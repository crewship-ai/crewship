package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// settleInterruptedAssignments closes the assignments that a restart, or the end
// of their container, cut off. Only a proven end counts: a run that may still
// have a process, or a runtime that does not answer, leaves the assignment and
// its agent as they are. Only the recovery loop calls it, after the pass
// that reads what runs have left.
func (s *Server) settleInterruptedAssignments(ctx context.Context) error {
	if s.db == nil || s.orchestrator == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	store := work.NewStore(s.db)
	parked, err := store.ParkedAssignments(ctx)
	if err != nil {
		return err
	}
	waiting := map[string]time.Time{}
	var failures, held []error
	for _, p := range parked {
		if ctx.Err() != nil {
			break
		}
		if s.orchestrator.RunLocallyOwned(p.RunID) {
			continue
		}
		ended := false
		if !p.Ended {
			since, seen := s.interruptedAssignments[p.RunID]
			if !seen {
				since = time.Now()
			}
			waiting[p.RunID] = since
			var why string
			ended, why, err = s.interruptedRunEnded(ctx, p.RunID, since)
			if err != nil {
				failures = append(failures, fmt.Errorf("interrupted assignment run %s: %w", p.RunID, err))
				continue
			}
			if !ended {
				if why != "" {
					held = append(held, fmt.Errorf("run %s: %s", p.RunID, why))
				}
				continue
			}
		}
		if _, err := store.SettleInterruptedAssignment(ctx, p.RunID, ended); err != nil {
			failures = append(failures, fmt.Errorf("interrupted assignment run %s: %w", p.RunID, err))
		}
	}
	s.interruptedAssignments = waiting
	if text := s.interruptedHeld.changed(errors.Join(held...)); text != "" && s.logger != nil {
		s.logger.Warn("interrupted assignments keep their agents", "reason", text)
	}
	return errors.Join(failures...)
}

// closeInterruptedWork also ends the records of the runs whose work it closed. A
// person may start the crew again right then, and before the next round.
func (s *Server) closeInterruptedWork(ctx context.Context) error {
	err := s.settleInterruptedAssignments(ctx)
	s.reconcileRecoveredRuntimes(ctx)
	return err
}

// interruptedRunEnded reports whether no process of the run is left and no
// result of it is coming any more. since is when the run was first looked at.
// why tells what the run is still held by, except for a short wait.
func (s *Server) interruptedRunEnded(ctx context.Context, runID string, since time.Time) (ended bool, why string, err error) {
	if s.state == nil || s.container == nil {
		return false, "there is no container runtime to ask", nil
	}
	raw, err := s.state.Get(ctx, "agent_runs", runID)
	if err != nil || len(raw) == 0 {
		return false, "its record is missing", err
	}
	var run orchestrator.RunState
	if err := json.Unmarshal(raw, &run); err != nil {
		return false, "", err
	}
	if run.ID != runID {
		return false, "its record names another run", nil
	}
	captured := run.Output != nil && run.Output.Version == 2
	if captured && run.Output.Unprojected != "" {
		return s.noProcessLeft(ctx, run, captured)
	}
	// A result has priority. The helper may still write it, and one that is there
	// is settled by the pass before this one.
	if captured {
		grace := lostCaptureGrace
		snapshot, readErr := s.orchestrator.ReadRetainedRunResult(ctx, run)
		if readErr == nil && snapshot.Complete || orchestrator.CaptureUnreadable(readErr) {
			grace = unreadableCaptureGrace
		}
		if time.Since(since) < grace {
			return false, "", nil
		}
		// A finished reply is the outcome however long it takes to read in. Only
		// one that the agent never finished is none.
		if readErr == nil && snapshot.Complete && snapshot.Result.Reason == "exited" {
			analysis, _, err := s.readRetainedRun(ctx, run, false)
			if err != nil || !analysis.Unknown {
				return false, "its finished reply is not read in yet", err
			}
		}
	}
	if gone, why, err := s.noProcessLeft(ctx, run, captured); err != nil || !gone || !captured {
		return gone && err == nil, why, err
	}
	if !s.lockRetainedOutput(ctx) {
		return false, "", nil
	}
	defer s.retainedOutputMu.Unlock()
	if err := s.orchestrator.SettleLostCapture(ctx, run, false); err != nil {
		return false, "", err
	}
	// The stop that a person had asked for is the outcome of its run.
	return true, "", s.flushRecoveredStops(ctx)
}

// noProcessLeft asks for the end of the container, or of the start the run
// belongs to. In a container that runs on, the execution itself must be over
// and nothing that it started may be left.
func (s *Server) noProcessLeft(ctx context.Context, run orchestrator.RunState, captured bool) (gone bool, why string, err error) {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if gone, err := orchestrator.RunRuntimeEnded(probe, s.container, run); err != nil || gone || !captured {
		return gone && err == nil, "its container still runs", err
	}
	return s.orchestrator.RunEndedLeavingNothing(ctx, run)
}
