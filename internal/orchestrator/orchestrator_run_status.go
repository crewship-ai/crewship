package orchestrator

// Status update + output-handler wrappers extracted from
// orchestrator_run.go. Pure file move; signatures and behavior unchanged.

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// redactionMarker is the prefix every scrubber replacement carries
// ("[REDACTED]" / "[REDACTED:<name>]"). We watch emitted output for it to
// fire the one-shot "scrubber active" system event without re-deriving which
// pattern matched.
const redactionMarker = "[REDACTED"

// wrapScrubHandler returns an output handler that scrubs credential patterns
// from streamed agent output, plus a flush func that MUST be called once the
// stream ends to drain any buffered tail.
//
// SC1 (HIGH, 2026-06 audit): the previous implementation called the stateless
// Scrubber.Scrub per event, so a secret split across two streamed deltas
// ("sk-ant-" then "api03-…") matched no pattern in either chunk and leaked.
// This version drives a stateful scrubber.StreamScrubber that carries an
// overlap buffer across Write calls, so a boundary-straddling secret is
// reassembled and redacted. secretValues (the run's loaded credential plain
// values) are registered for value-aware redaction — catching the literal
// secrets AND their base64/hex/url-encoded/reversed forms even when streamed
// in pieces.
//
// The StreamScrubber wraps a FRESH per-run scrubber.New() (not o.scrubber):
// AddSecretValues mutates the underlying Scrubber by adding patterns, so
// reusing the shared instance would leak one run's credential patterns into
// every other run's output (over-redaction + unbounded growth). Each run gets
// its own isolated base.
//
// Ordering: streamed text/thinking deltas feed the StreamScrubber; any other
// event type (tool_call, tool_result, system, …) first flushes the buffered
// text tail (so output stays in order) and is then scrubbed statelessly before
// forwarding. Call flush() exactly once after the stream drains.
func (o *Orchestrator) wrapScrubHandler(handler EventHandler, secretValues []string) (EventHandler, func()) {
	if handler == nil {
		return handler, func() {}
	}

	base := scrubber.New()
	ss := scrubber.NewStreamScrubber(base)
	if len(secretValues) > 0 {
		ss.AddSecretValues(secretValues...)
	}

	var scrubNotified bool
	notify := func() {
		if scrubNotified {
			return
		}
		scrubNotified = true
		handler(AgentEvent{
			Type:      "system",
			Content:   "[security] Credential pattern detected in agent output -- redacted by stdout scrubber",
			Timestamp: time.Now(),
		})
		o.logger.Warn("scrubber redacted credential in agent output")
	}

	// Remember the type of the most recent streamed delta so a buffered tail
	// is flushed under its original type ("thinking" stays "thinking") instead
	// of being relabeled "text".
	lastStreamType := "text"
	flush := func() {
		tail := ss.Flush()
		if tail == "" {
			return
		}
		if strings.Contains(tail, redactionMarker) {
			notify()
		}
		handler(AgentEvent{Type: lastStreamType, Content: tail, Timestamp: time.Now()})
	}

	wrapped := func(event AgentEvent) {
		// Tool arguments, results' details and error lists travel in Metadata
		// and reach the same viewers and the same stored history as Content.
		if meta, redacted := scrubEventMetadata(base, event.Metadata); redacted {
			event.Metadata = meta
			notify()
		}
		switch event.Type {
		case "text", "thinking":
			// A type transition (text↔thinking) with content still buffered
			// would otherwise relabel the held tail; flush it under the prior
			// type first, then switch.
			if event.Type != lastStreamType {
				flush()
				lastStreamType = event.Type
			}
			out := ss.Write(event.Content)
			if out == "" {
				// Held entirely in the overlap buffer; nothing safe to emit
				// yet. The content is released by a later Write or flush().
				return
			}
			if strings.Contains(out, redactionMarker) {
				notify()
			}
			event.Content = out
			handler(event)
		default:
			// Preserve ordering: drain any buffered text before this
			// non-text event, then scrub the event's own content with the
			// stateless pass (single, self-contained payloads can't straddle
			// the stream the way text deltas do).
			flush()
			scrubbed := base.Scrub(event.Content)
			if scrubbed != event.Content && strings.Contains(scrubbed, redactionMarker) {
				notify()
			}
			event.Content = scrubbed
			handler(event)
		}
	}

	return wrapped, flush
}

func (o *Orchestrator) updateRunStatusForRun(ctx context.Context, req AgentRunRequest, runID, status string) {
	o.updateRunStatusWithLogger(ctx, runID, status, o.loggerForRun(req))
}

func (o *Orchestrator) updateRunStatusWithLogger(ctx context.Context, runID, status string, logger *slog.Logger) {
	found := false
	change := func(raw []byte) ([]byte, error) {
		if raw == nil {
			return nil, nil
		}
		found = true
		var run RunState
		if err := json.Unmarshal(raw, &run); err != nil {
			return nil, err
		}
		run.Status = status
		run.LastActivity = time.Now()
		return json.Marshal(run)
	}
	// The end of a run is often written because its context ended, and unlike
	// Set, Update refuses such a context. The run would read as running for good.
	ctx = context.WithoutCancel(ctx)
	var err error
	if atomic, ok := o.state.(provider.AtomicStateProvider); ok {
		// Read and written in one transaction: a stop stored in between must stay.
		err = atomic.Update(ctx, "agent_runs", runID, change)
	} else {
		var data []byte
		if data, err = o.state.Get(ctx, "agent_runs", runID); err == nil {
			if data, err = change(data); err == nil && found {
				err = o.state.Set(ctx, "agent_runs", runID, data)
			}
		}
	}
	if err != nil {
		logger.Error("updateRunStatus: not stored", "run_id", runID, "status", status, "error", err)
	} else if !found {
		logger.Warn("updateRunStatus: run not found", "run_id", runID)
	}
}

// failRun marks a run terminal: it persists the status via updateRunStatus
// and emits the matching agent.run.* audit row via recordRunAudit. The two
// calls always travel together at RunAgent's terminal return points.
func (o *Orchestrator) failRun(ctx context.Context, req AgentRunRequest, runID, status string) {
	o.updateRunStatusForRun(ctx, req, runID, status)
	o.recordRunAudit(ctx, req, runID, status)
}

// runAuditActions maps a terminal RunState.Status value onto the
// agent.run.* audit action name. "running" (the detached-exec
// continuation case — see the "still running" branch in RunAgent) is
// deliberately absent: it isn't a terminal outcome, so it produces no
// audit row here.
var runAuditActions = map[string]string{
	"completed": "agent.run.completed",
	"error":     "agent.run.failed",
	"cancelled": "agent.run.cancelled",
}

// recordRunAudit emits a single agent.run.* audit-log row (#1207) when a
// run reaches a terminal state. Called once per RunAgent invocation,
// immediately alongside the matching updateRunStatus call at each of
// RunAgent's terminal return points — never inside a loop — so the
// granularity matches agent.hired (internal/api/agents_hire.go): one row
// per completed lifecycle event, not one per internal step or LLM turn.
func (o *Orchestrator) recordRunAudit(ctx context.Context, req AgentRunRequest, runID, status string) {
	action, ok := runAuditActions[status]
	if !ok {
		return
	}
	o.getAuditLog().RecordAudit(ctx, action, "agent_run", runID, req.OpenedByUserID, req.WorkspaceID, map[string]any{
		"agent_id":   req.AgentID,
		"agent_slug": req.AgentSlug,
		"crew_id":    req.CrewID,
		"mission_id": req.MissionID,
		"chat_id":    req.ChatID,
	})
}
