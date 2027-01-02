package orchestrator

import (
	"context"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// ChatSpanRecorder is installed by the chat bridge and, through
// RecordToolSpans, for scheduled, webhook, assignment and peer runs. Routine
// children already have a recorder anchored to the parent pipeline and step.
func (o *Orchestrator) ChatSpanRecorder(ctx context.Context, req AgentRunRequest) *AgentSpanRecorder {
	if req.strictContentPrivacy || req.RunID == "" {
		return nil
	}
	ctx = journal.WithRunID(ctx, req.RunID)
	r := NewAgentSpanRecorder(req.RunID, "", func(s RunAgentSpan) {
		severity := "info"
		if s.Status != "ok" {
			severity = "warn"
		}
		_, _ = o.getJournal().Emit(ctx, JournalEntry{
			WorkspaceID: req.WorkspaceID, CrewID: req.CrewID, AgentID: req.AgentID, MissionID: req.MissionID,
			Type: string(journal.EntryRunAgentSpan), Severity: severity, ActorType: "orchestrator", ActorID: req.RunID,
			Summary: "Tool call " + s.Name,
			Payload: map[string]any{
				"run_id": s.RunID, "seq": s.Seq, "kind": s.Kind, "name": s.Name,
				"started_at": s.StartedAt.UTC().Format(time.RFC3339Nano), "duration_ms": s.DurationMs,
				"status": s.Status, "attributes": s.Attributes,
			},
		})
	})
	r.metadataOnly = true
	return r
}

// Project only known categories. Even a tool name may be user-controlled.
func (r *AgentSpanRecorder) emitMetadata(p pendingToolUse, end time.Time, meta map[string]any) {
	kind := DeriveSpanKind(p.name, nil)
	name := kind
	if p.mcp {
		kind, name = "mcp_tool", "MCP"
	} else if p.name == "shell" {
		kind, name = "bash", "shell"
	}
	attrs := map[string]string{}
	status := toolSpanStatus(meta, attrs)
	if p.codex && meta != nil {
		switch outcome, _ := meta["outcome"].(string); outcome {
		case "completed", "failed", "namespace", "proxy", "denied", "unknown":
			attrs["outcome"] = outcome
		}
		if cause, _ := meta["cause"].(string); codexToolCause(cause) != "" {
			attrs["cause"] = codexToolCause(cause)
		}
		if code, ok := meta["exit_code"].(int); ok {
			attrs["exit_code"] = strconv.Itoa(code)
		}
	}
	if p.diagnostic != "" && codexDiagnosis(attrs["outcome"]) == "" {
		status = "error"
		attrs["outcome"] = p.diagnostic
	}
	s := RunAgentSpan{
		RunID: r.runID, StepID: r.stepID, Seq: r.seq, Kind: kind, Name: name, Status: status,
		StartedAt: p.startedAt, DurationMs: max(0, end.Sub(p.startedAt).Milliseconds()), Attributes: attrs,
	}
	r.seq++
	r.sink(s)
}

// Finish accounts for interrupted calls, without turning a missing
// completion into a success or duplicating a paired call.
func (r *AgentSpanRecorder) Finish() {
	if r == nil {
		return
	}
	for id, p := range r.pending {
		delete(r.pending, id)
		if r.seq >= RunAgentSpanMaxPerStep {
			r.dropped++
			continue
		}
		r.emitMetadata(p, time.Now(), nil)
	}
}

// setToolEvidence keeps an unconfirmed outcome out of the binary "ok" bucket.
// It is only for tool_result events. A run can recover or finish independently.
func setToolEvidence(meta map[string]any, failed, confirmed bool) {
	meta["is_error"] = failed || !confirmed
	if !failed && !confirmed {
		meta["outcome"] = "unknown"
	}
}

// Keep the full trace and the metadata-only chat projection in agreement.
func toolSpanStatus(meta map[string]any, attrs map[string]string) string {
	switch {
	case meta == nil:
		attrs["outcome"] = "incomplete"
		return "error"
	case meta["outcome"] == "unknown":
		attrs["outcome"] = "unknown"
		return "error"
	case meta["is_error"] == true:
		return "error"
	case meta["outcome"] == "running":
		attrs["outcome"] = "running"
		return "running"
	default:
		return "ok"
	}
}
