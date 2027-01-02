package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/journal"
)

// journalCallerUnproven records that a crew's request named a person without
// proof that it acts for them.
const journalCallerUnproven = journal.EntryType("agent.caller_unproven")

// Refusals of a person nobody proved. The hint is only for a route where the
// agent may act on its own.
const (
	unprovenPersonText = "This request names a person without proof."
	unprovenPersonHint = " Send it without X-Caller-User-Id to act as the agent."
)

// agentMayAct is false for the routes that always need a person.
func agentMayAct(r *http.Request) bool {
	switch r.Pattern {
	case "POST /api/v1/internal/credentials", "POST /api/v1/internal/credentials/{credentialId}/rotate":
		return false
	}
	return true
}

// refuseUnprovenPerson answers an internal request that names a person in
// X-Caller-User-Id without a valid signature, before the route does anything.
// It runs once the internal token is accepted. A run token that is not valid,
// or is missing where next needs one, keeps its own refusal. It reports whether
// it answered.
func (h *InternalHandler) refuseUnprovenPerson(w http.ResponseWriter, r *http.Request, next http.Handler, workspaceID, crewID string) bool {
	claimed := r.Header.Get("X-Caller-User-Id")
	if claimed == "" || verifyCallerSignature(r, workspaceID, claimed) {
		return false
	}
	if workspaceID != "" && InternalTokenWorkspaceFromContext(r.Context()) != "" {
		if _, ok := provenAgentCaller(r, h.internalToken); !ok {
			if r.Header.Get("X-Crewship-Run-Token") != "" {
				replyError(w, http.StatusUnauthorized, "the run token is not valid")
				return true
			}
			if _, needsAgent := next.(agentWriteHandler); needsAgent {
				return false // next refuses it
			}
		}
	}
	h.noteUnprovenPerson(r, workspaceID, crewID)
	text := unprovenPersonText
	if agentMayAct(r) {
		text += unprovenPersonHint
	}
	replyError(w, http.StatusForbidden, text)
	return true
}

// noteUnprovenPerson journals such a refusal. One entry per crew and route in
// about two hours: a script may retry every second. The name is only a claim,
// so neither the journal nor the log repeats it.
func (h *InternalHandler) noteUnprovenPerson(r *http.Request, workspaceID, crewID string) {
	call := internalCallName(r)
	key := strings.Join([]string{workspaceID, crewID, call}, "\x00")
	if !h.unprovenCallerNoted.First(key) {
		return
	}
	h.logger.Warn("internal API: a request that names a person without proof was refused",
		"call", call, "crew_id", crewID, "remote_addr", r.RemoteAddr)
	if workspaceID == "" {
		return
	}
	if _, err := h.journal.Emit(context.WithoutCancel(r.Context()), journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Type:        journalCallerUnproven,
		Severity:    journal.SeverityWarn,
		ActorType:   journal.ActorSystem,
		ActorID:     "internal-api",
		Summary:     "an agent's request that named a person without proof was refused",
		Payload:     map[string]any{"call": call},
	}); err != nil {
		h.unprovenCallerNoted.Forget(key) // the next one tries again
		h.logger.Warn("internal API: journaling an unproven caller failed", "error", err)
	}
}

// internalCallName names the route without the ids in the path: the pattern the
// router matched, or only the method when there is none.
func internalCallName(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	return r.Method
}
