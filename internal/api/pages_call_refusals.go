package api

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Pages — calls of an agent that were refused for what the agent is doing now,
// not for its rights (docs/specs/pages.md §7.1b).

// journalPageCallRefused records such a refusal.
const journalPageCallRefused = journal.EntryType("page.agent_call_refused")

// pageQuestionSourceRefusal refuses the page's source and draft while the agent
// answers a question about the page.
var pageQuestionSourceRefusal = &pagePushRefusal{code: "question_read_only", reason: pageQuestionSourceText}

// journalAgentCallRefused writes one entry per agent, kind of call and reason,
// and again after about two hours: a script may retry every second. It must not
// run inside a transaction. Every member can read the journal, so the page is
// not named. An agent of another crew is not named either, it is only what the
// caller claimed.
func (h *PageHandler) journalAgentCallRefused(ctx context.Context, code, operation, workspace, crew, agent string) {
	if h.journal == nil {
		return
	}
	call, _, _ := strings.Cut(operation, " ")
	if agent = strings.TrimSpace(agent); code == errCodeAgentNotInCrew || code == errCodeInvalidRunToken {
		agent = ""
	}
	key := strings.Join([]string{workspace, crew, agent, call, code}, "\x00")
	if !h.refusedCallJournaled.First(key) {
		return
	}
	if _, err := h.journal.Emit(ctx, journal.Entry{
		WorkspaceID: workspace,
		CrewID:      crew,
		AgentID:     agent,
		Type:        journalPageCallRefused,
		Severity:    journal.SeverityWarn,
		ActorType:   journal.ActorSystem,
		ActorID:     "pages",
		Summary:     "an agent's page call was refused",
		Payload:     map[string]any{"code": code, "call": call},
	}); err != nil {
		h.refusedCallJournaled.Forget(key) // the next refusal tries again
		if h.logger != nil {
			h.logger.Warn("pages: journaling a refused agent call failed", "code", code, "error", err)
		}
	}
}

// requireDraftNotAskedAbout repeats InternalProject's question check in the
// transaction that saves the draft: the message may have come meanwhile. A
// person's own save is not an answer to anything.
func (h *PageHandler) requireDraftNotAskedAbout(w http.ResponseWriter, r *http.Request, tx *sql.Tx, rec *pageRecord) bool {
	actor := projectAgentFrom(r.Context())
	if actor == nil {
		return true
	}
	asking, err := h.pageQuestionLive(context.WithValue(r.Context(), pageAuthReaderKey{}, tx), actor.WorkspaceID, actor.CrewID, actor.AgentID, actor.run, rec.ID)
	if err != nil {
		replyInternalError(w, h.logger, "resolve page question", err)
		return false
	}
	if asking {
		_ = tx.Rollback()
		h.replyAgentCallRefused(r.Context(), w, pageQuestionSourceRefusal, "project save", actor.WorkspaceID, actor.CrewID, actor.AgentID)
	}
	return !asking
}
