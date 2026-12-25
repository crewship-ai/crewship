package api

import (
	"context"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/database/accessreads"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/work"
)

type craftNativeAgentToolEvent struct {
	Operation  string `json:"operation"`
	Status     int    `json:"status"`
	At         string `json:"at"`
	HolderKind string `json:"holder_kind,omitempty"`
	// Reason is the refusal's code (craftagent), never document content.
	Reason  string                     `json:"reason,omitempty"`
	Receipt *mooring.NativeSaveReceipt `json:"receipt,omitempty"`
}

type craftNativeAgentTaskStatus struct {
	WorkID               string                      `json:"work_id"`
	State                string                      `json:"state"`
	Application          string                      `json:"application"`
	AgentID              string                      `json:"agent_id"`
	RunID                string                      `json:"run_id"`
	GrantClosed          bool                        `json:"grant_closed"`
	OperationInflight    bool                        `json:"operation_inflight"`
	Uncertain            bool                        `json:"uncertain"`
	TimelineDurability   string                      `json:"timeline_durability"`
	Events               []craftNativeAgentToolEvent `json:"events"`
	LastCommittedReceipt *mooring.NativeSaveReceipt  `json:"last_committed_receipt,omitempty"`
	// Outcome is "saved" once this run has a committed receipt, or
	// "proposal" when it recorded a proposal for the human to review.
	Outcome    string `json:"outcome,omitempty"`
	ProposalID string `json:"proposal_id,omitempty"`
	// Reply is the agent's own closing answer once it ended. Failure says why
	// nothing changed when there is no answer. Both are for the person who
	// started the task and live only in this server's memory.
	Reply   string `json:"reply,omitempty"`
	Failure string `json:"failure,omitempty"`
}

type nativeAgentStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *nativeAgentStatusWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.ResponseWriter.Header().Set("Content-Type", "application/json")
	w.ResponseWriter.Header().Set("X-Content-Type-Options", "nosniff")
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *nativeAgentStatusWriter) Write(raw []byte) (int, error) {
	w.ResponseWriter.Header().Set("Content-Type", "application/json")
	w.ResponseWriter.Header().Set("X-Content-Type-Options", "nosniff")
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(raw)
}

// This is an original human's private task observation, never a grant. Only
// actual host outcomes are projected; no document bytes, prompts or tokens.
func (m *craftNativeAgentManager) taskStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if m == nil || !m.enabled || !m.human.enabled {
		replyError(w, 503, "native Craft agents unavailable")
		return
	}
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		replyError(w, 403, "native task status denied")
		return
	}
	id := r.PathValue("workID")
	if !mooring.ValidWireIdentifier(id) {
		replyError(w, 404, "native task unavailable")
		return
	}
	tx, err := m.writer(r.Context())
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	defer tx.Rollback()
	defer accessreads.Bind(r.Context(), m.human.pages.db, tx)()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	workspace := WorkspaceIDFromContext(ctx)
	page, err := m.human.pages.loadPageForRead(ctx, workspace, r.PathValue("slug"))
	if err != nil {
		replyError(w, 403, "native task status denied")
		return
	}
	scope := mooring.EditLeaseScope{WorkspaceID: workspace, ArtifactID: page.ID}
	// Watching one's own task is a read; starting and stopping it stay writes.
	var proof craftNativeProof
	if proof, err = m.human.pageAuthority(ctx, tx, source, scope, false); err != nil || !proof.privateRead {
		replyError(w, 403, "native task status denied")
		return
	}
	m.mu.Lock()
	e := m.entries[id]
	valid := e != nil && e.seal == m.seal && e.grant.Scope == scope && e.grant.Source.UserID == source.UserID
	m.mu.Unlock()
	if !valid {
		replyError(w, 404, "native task unavailable")
		return
	}
	var state string
	if err = tx.QueryRowContext(ctx, `SELECT state FROM work_items WHERE id=? AND workspace_id=? AND domain_kind=? AND domain_id=? AND authorized_by_user_id=?`, id, workspace, craftNativeAgentDomain, page.ID, source.UserID).Scan(&state); err != nil {
		replyError(w, 404, "native task unavailable")
		return
	}
	result := craftNativeAgentTaskStatus{WorkID: id, State: state, Application: e.grant.Application, AgentID: e.grant.AgentID, Events: []craftNativeAgentToolEvent{}, OperationInflight: true, Uncertain: true, TimelineDurability: "current-host-only"}
	// A long engine call must not block a human's observation or stop control.
	if e.callMu.TryLock() {
		result.OperationInflight = false
		result.Uncertain = false
		if e.tool != nil {
			result.Uncertain = e.tool.uncertain
			events := make([]craftNativeAgentToolEvent, len(e.tool.events))
			copy(events, e.tool.events)
			for i := range events {
				if events[i].Receipt != nil {
					receipt := *events[i].Receipt
					events[i].Receipt = &receipt
				}
			}
			result.Events = events
			if e.tool.lastReceipt != nil {
				receipt := *e.tool.lastReceipt
				result.LastCommittedReceipt = &receipt
				result.Outcome = craftNativeAgentOutcomeSaved
			} else if e.tool.proposal != nil {
				result.Outcome = craftNativeAgentOutcomeProposal
				result.ProposalID = e.tool.proposal.ID
			}
		}
		e.callMu.Unlock()
	}
	m.mu.Lock()
	result.RunID = e.attempt.runID
	result.GrantClosed = e.closed
	ended := e.ended
	if ended {
		result.Reply = e.reply
	}
	m.mu.Unlock()
	if ended && result.Reply == "" && result.Outcome == "" && !result.Uncertain && state != string(work.StateCancelled) {
		result.Failure = craftAgentTaskFailure(lastCraftAgentRefusal(result.Events))
	}
	if proof, err = m.human.pageAuthority(ctx, tx, source, scope, false); err != nil || !proof.privateRead {
		replyError(w, 403, "native task status denied")
		return
	}
	if err = tx.Commit(); err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if !m.human.pages.auditNativeDocumentRead(w, r, proof.record, 0) {
		return
	}
	writeJSON(w, 200, result)
}

func recordNativeAgentToolEvent(e *craftNativeAgentEntry, input craftNativeAgentToolRequest, event craftNativeAgentToolEvent, status int) {
	if input.Operation == "apply" && status == 200 {
		if attempt := e.tool.requests[input.RequestID]; attempt != nil && attempt.receipt != nil {
			copy := *attempt.receipt
			event.Receipt = &copy
		}
	}
	appendNativeAgentToolEvent(e.tool, event, status)
}

// appendNativeAgentToolEvent keeps the last 64 events of a task.
func appendNativeAgentToolEvent(state *craftNativeAgentToolState, event craftNativeAgentToolEvent, status int) {
	event.Status = status
	event.At = time.Now().UTC().Format(time.RFC3339Nano)
	state.events = append(state.events, event)
	if len(state.events) > 64 {
		state.events = append([]craftNativeAgentToolEvent(nil), state.events[len(state.events)-64:]...)
	}
}
