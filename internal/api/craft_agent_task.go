package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// A native Craft task ("Agent > Edit") works on its one document with the same
// tools as a chat: craft_documents, craft_tools, craft_call and craft_undo
// through craftagent. What differs is only the authority: the task's own
// grant, checked by checkRun on every read and write, instead of a chat run's
// attachment. Where a chat would refuse or ask, a task leaves a proposal.

// taskUsesCraftAgent says whether the task's document has craftagent tools:
// a registered adapter and the workspace flag, as in a chat. A Sheet keeps the
// craft_apply path; its chat tools are bound to a chat run.
func (m *craftNativeAgentManager) taskUsesCraftAgent(ctx context.Context, g craftNativeAgentGrant) bool {
	return m.craftAgentOn(ctx, m.human.pages.db, g.Scope.WorkspaceID, g.Application)
}

func (m *craftNativeAgentManager) craftAgentOn(ctx context.Context, q featureflags.RowQuerier, workspaceID, app string) bool {
	if app == craftapps.Sheet {
		return false
	}
	_, ok := m.config.CraftAgents.Lookup(app)
	return ok && craftagent.DBFlags{DB: q}.Enabled(ctx, workspaceID, app)
}

// runAuthority names the run, its agent and its person.
func (e *craftNativeAgentEntry) runAuthority() artifactRunAuthority {
	if e.chat != nil {
		return e.chat.authority
	}
	g := e.grant
	return artifactRunAuthority{WorkspaceID: g.Scope.WorkspaceID, AgentID: g.AgentID, CrewID: g.CrewID, RunID: e.attempt.runID,
		HumanUserID: g.Source.UserID, ChatID: g.Original.ChatID, MessageID: g.MessageID}
}

// taskTools is the entry's tool state. The caller holds callMu.
func (e *craftNativeAgentEntry) taskTools() *craftNativeAgentToolState {
	if e.tool == nil {
		e.tool = &craftNativeAgentToolState{requests: make(map[string]*craftNativeAgentToolAttempt)}
	}
	return e.tool
}

// craftAgentTaskTools serves one craftagent request of a confirmed task. It
// answers false when the request comes from no task, and has then written
// nothing.
func (m *craftNativeAgentManager) craftAgentTaskTools(w http.ResponseWriter, r *http.Request) bool {
	bound, e, err := m.bindTool(r)
	if err != nil || e.chat != nil {
		return false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(craftNativeChatRunWriteWindow))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, craftagent.MaxParamsBytes+16<<10))
	var req craftAgentToolsRequest
	if err != nil || json.Unmarshal(raw, &req) != nil {
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonInvalid, nil))
		return true
	}
	ctx, a := bound.Context(), e.runAuthority()
	if !m.taskUsesCraftAgent(ctx, e.grant) {
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonFeatureOff, nil))
		return true
	}
	if req.Op == "create" || req.Doc != "" && req.Doc != e.grant.Scope.ArtifactID {
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonNotBound, nil))
		return true
	}
	operation := "read"
	switch req.Op {
	case "undo":
		operation = "apply"
	case "call":
		if p, ok := craftagent.PolicyFor(e.grant.Application); ok {
			if t, ok := p.Tool(req.Tool); ok && t.Access != craftagent.AccessRead {
				operation = "apply"
			}
		}
	}
	if !m.human.apps.agentsAllow(ctx, e.grant.Application, craftAgentToolOperation(operation)) {
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonAgentPolicy, nil))
		return true
	}
	// One call at a time, as for the task's other tools: the runtime reads
	// this state when the agent ends.
	e.callMu.Lock()
	defer e.callMu.Unlock()
	state := e.taskTools()
	svc, b, adapter, refusal := m.bindCraftAgentDocument(ctx, e, &a)
	if refusal != nil {
		replyCraftAgentRefusal(w, refusal)
		return true
	}
	var out craftagent.Outcome
	switch req.Op {
	case "documents":
		d := b.Document
		writeJSON(w, http.StatusOK, craftAgentDocumentsReply{Documents: []craftAgentDocumentLine{{PageID: d.PageID, App: d.App, Format: d.Format, Name: d.Name, Version: d.Head,
			Source: b.Source, Write: b.Write, Handoff: adapter.Handoff(d), Enabled: true}}})
		return true
	case "tools":
		res, err := svc.Tools(ctx, adapter, b, craftagent.Query{Text: req.Query, Tool: req.Tool, Limit: req.Limit, Offset: req.Offset, Withheld: req.Withheld})
		if err != nil {
			replyCraftAgentRefusal(w, craftagent.AsRefusal(err))
			return true
		}
		writeJSON(w, http.StatusOK, res)
		return true
	case "call":
		if state.proposal != nil && operation == "apply" {
			// The change builds on the task's own open proposal, so it goes there too.
			if id, _, err := svc.Store.(*craftAgentHost).openProposal(ctx, b.Document.Head); err != nil {
				replyCraftAgentRefusal(w, craftagent.AsRefusal(err))
				return true
			} else if id != "" {
				b.Propose = true
			}
		}
		out = svc.Call(ctx, adapter, b, craftagent.Call{Tool: req.Tool, Params: req.Params, BaseVersion: req.BaseVersion, RequestID: req.RequestID, CopyAs: req.CopyAs})
	case "undo":
		if b.Propose {
			replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonNotUndoable, nil))
			return true
		}
		out = svc.Undo(ctx, adapter, b, req.Version, req.RequestID)
	default:
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonInvalid, nil))
		return true
	}
	status := http.StatusOK
	if out.Refusal != nil {
		status = craftagent.HTTPStatus(out.Refusal.Reason)
	}
	rememberCraftAgentTaskCall(state, operation, req.RequestID, status, out)
	writeJSON(w, status, out)
	return true
}

// rememberCraftAgentTaskCall keeps what the runtime and the person's task view
// need: that a call happened and how it ended, never what it contained.
func rememberCraftAgentTaskCall(state *craftNativeAgentToolState, operation, requestID string, status int, out craftagent.Outcome) {
	event := craftNativeAgentToolEvent{Operation: operation}
	switch {
	case out.Refusal != nil:
		event.Reason = out.Refusal.Reason
		if out.Refusal.Reason == craftagent.ReasonHolderHuman {
			event.HolderKind = "human"
		}
	case out.Status == craftagent.StatusProposed:
		event.Operation = "propose"
	case out.Status == craftagent.StatusSaved && !out.Replayed && state.lastReceipt != nil:
		receipt := *state.lastReceipt
		event.Receipt = &receipt
	}
	if operation == "apply" {
		switch {
		case out.Refusal != nil && out.Refusal.Reason == craftagent.ReasonUncertain:
			// Only the same request can tell; the task does not end as saved.
			state.uncertain, state.uncertainRequest = true, requestID
		case state.uncertain && state.uncertainRequest == requestID && (out.Refusal == nil || out.Refusal.Retry != craftagent.RetrySameRequest):
			state.uncertain, state.uncertainRequest = false, ""
		}
	}
	appendNativeAgentToolEvent(state, event, status)
}

// openProposal is this task's own proposal while it is still undecided over
// latest: the document as the agent left it.
func (h *craftAgentHost) openProposal(ctx context.Context, latest int64) (string, []byte, error) {
	if h.e.chat != nil || h.e.tool == nil || h.e.tool.proposal == nil || h.e.tool.proposal.SessionID != craftNativeAgentPrincipal(h.e).SessionID {
		return "", nil, nil
	}
	p, err := h.store.ProposalContent(ctx, h.e.grant.Scope, h.e.tool.proposal.ID)
	if errors.Is(err, mooring.ErrNativeProposalNotFound) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, craftAgentStoreRefusal(err)
	}
	if p.State != "open" || p.BaseVersion != latest {
		return "", nil, nil
	}
	return p.ID, p.Content, nil
}

// Propose records the task's change for a person to accept or reject.
func (h *craftAgentHost) Propose(ctx context.Context, _ craftagent.Binding, base int64, summary string, candidate []byte, rec craftagent.AuditRecord) (string, error) {
	if err := h.authorised(ctx); err != nil {
		return "", err
	}
	replaces, _, err := h.openProposal(ctx, base)
	if err != nil {
		return "", err
	}
	upload, err := h.store.ReserveUpload(ctx, h.e.grant.Scope, nativeAgentReservation(h.store, len(candidate)))
	if err != nil {
		return "", craftAgentStoreRefusal(err)
	}
	defer upload.Close()
	p, err := h.store.ProposeInstead(upload.Context(ctx), h.e.grant.Scope, base, rec.RequestID, summary, candidate, replaces)
	if err != nil {
		return "", craftAgentStoreRefusal(err)
	}
	h.e.taskTools()
	rememberNativeAgentProposal(h.e, rec.RequestID, p)
	rec.ProposalID = p.ID
	if _, err := h.m.recordCraftAgentTool(context.WithoutCancel(ctx), h.e, rec); err != nil {
		slog.Warn("craft agent proposal: audit line failed", "run_id", h.e.attempt.runID, "error", err)
	}
	return p.ID, nil
}

// craftAgentReplyLimit bounds the answer kept for the person.
const craftAgentReplyLimit = 4000

// craftAgentReply collects the agent's closing words: the text after its last
// tool call. They stay in this process's memory, for the person who started
// the task; they are not logged, journaled or stored.
type craftAgentReply struct {
	mu     sync.Mutex
	text   strings.Builder
	result string
}

func (c *craftAgentReply) observe(event orchestrator.AgentEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch event.Type {
	case "tool_call":
		c.text.Reset()
	case "text":
		if room := craftAgentReplyLimit - c.text.Len(); room > 0 {
			c.text.WriteString(event.Content[:min(room, len(event.Content))])
		}
	case "result":
		c.result = event.Content[:min(craftAgentReplyLimit, len(event.Content))]
	}
}

func (c *craftAgentReply) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	text := c.text.String()
	if strings.TrimSpace(text) == "" {
		text = c.result
	}
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "")
	}
	return strings.TrimSpace(text)
}

// lastCraftAgentRefusal is why the task's last change was refused, or "".
func lastCraftAgentRefusal(events []craftNativeAgentToolEvent) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Operation != "read" {
			return events[i].Reason
		}
	}
	return ""
}

// craftAgentTaskFailure says in the person's words why a task that ended
// without an answer changed nothing. reason is the last refusal, or "".
func craftAgentTaskFailure(reason string) string {
	if reason == "" {
		return "The agent stopped before it finished. The document is unchanged."
	}
	return craftConfirmedMessage(reason)
}
