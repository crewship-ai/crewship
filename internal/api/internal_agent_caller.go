package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// provenCaller is the agent run behind a request a crew's sidecar made. It names
// the run whose token was presented, which is not independent proof of which
// process inside the container presented it.
type provenCaller struct{ AgentID, RunID string }

type provenCallerKey struct{}

func provenCallerFromContext(ctx context.Context) provenCaller {
	c, _ := ctx.Value(provenCallerKey{}).(provenCaller)
	return c
}

// provenAgentCaller reads the run token against the workspace and crew the
// internal token is bound to. A token of another crew, or none, proves nobody.
func provenAgentCaller(r *http.Request, secret string) (provenCaller, bool) {
	ws, crew := InternalTokenWorkspaceFromContext(r.Context()), InternalTokenCrewFromContext(r.Context())
	proof := r.Header.Get("X-Crewship-Run-Token")
	if ws == "" || proof == "" {
		return provenCaller{}, false
	}
	tokenWS, agent, run, ok := internaltoken.ValidateAgentRunToken(internaltoken.DeriveAgentRunKey(secret, ws, crew), proof)
	if !ok || tokenWS != ws || agent == "" || run == "" {
		return provenCaller{}, false
	}
	return provenCaller{AgentID: agent, RunID: run}, true
}

// agentRead tells next which agent run asks, when one is named.
func (h *InternalHandler) agentRead(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if caller, ok := provenAgentCaller(r, h.internalToken); ok {
			r = r.WithContext(context.WithValue(r.Context(), provenCallerKey{}, caller))
		}
		next(w, r)
	})
}

// workReader is whose reading rights decide about handed-on work an agent asks
// for: the person its run acts for, at this moment. Without one it reads what
// belongs to the workspace, and a run nobody asked for also what it handed out
// itself. The server's own calls read everything.
type workReader struct {
	all        bool
	person     string
	agent, run string // of a run nobody asked for
	chat       string
}

func workReaderFor(r *http.Request, db *sql.DB, workspaceID string) (workReader, error) {
	if InternalTokenWorkspaceFromContext(r.Context()) == "" {
		return workReader{all: true}, nil
	}
	caller := provenCallerFromContext(r.Context())
	if caller.RunID == "" {
		return workReader{}, nil
	}
	a, err := runauthority.Resolve(r.Context(), db, caller.RunID, caller.AgentID, workspaceID)
	switch {
	case errors.Is(err, runauthority.ErrUnavailable), errors.Is(err, runauthority.ErrIdentityMismatch), errors.Is(err, runauthority.ErrRequesterStale):
		return workReader{}, nil
	case err != nil:
		return workReader{}, err
	case a.HumanAuthority != nil:
		return workReader{person: a.HumanAuthority.UserID}, nil
	}
	return workReader{agent: caller.AgentID, run: caller.RunID, chat: a.ChatID}, nil
}

// assignment is the condition on `assignments a`.
func (v workReader) assignment() (string, []any) {
	switch {
	case v.all:
		return "1", nil
	case v.person != "":
		return chataudience.AssignmentReadSQL("a"), chataudience.HandedWorkReadArgs(v.person)
	case v.chat == "":
		return chataudience.AssignmentOpenSQL("a"), nil
	}
	return "(" + chataudience.AssignmentOpenSQL("a") + ` OR (a.chat_id=? AND a.assigned_by_id=? AND COALESCE(a.chat_origin_id,'')=''
 AND julianday(a.created_at)>=(SELECT MIN(julianday(substr(j.ts,1,19))) FROM journal_entries j WHERE j.trace_id=? AND j.workspace_id=a.workspace_id AND j.entry_type='run.started')))`, []any{v.chat, v.agent, v.run}
}

// mission is the condition on `missions m`, missionTask on its `mission_tasks mt`.
func (v workReader) mission() (string, []any) {
	switch {
	case v.all:
		return "1", nil
	case v.person != "":
		return chataudience.MissionReadSQL("m"), chataudience.HandedWorkReadArgs(v.person)
	case v.run == "":
		return chataudience.MissionSharedSQL("m"), nil
	}
	return "(" + chataudience.MissionSharedSQL("m") + ` OR (m.author_run_id=? AND COALESCE(m.chat_origin_id,'')=''))`, []any{v.run}
}

func (v workReader) missionTask() (string, []any) {
	switch {
	case v.all:
		return "1", nil
	case v.person != "":
		return chataudience.MissionTaskReadSQL, chataudience.MissionTaskReadArgs(v.person)
	case v.run == "":
		return chataudience.MissionTaskOpenSQL, nil
	}
	return "(" + chataudience.MissionTaskOpenSQL + ` OR (m.author_run_id=? AND COALESCE(m.chat_origin_id,'')=''
 AND NOT EXISTS (SELECT 1 FROM assignments asked WHERE asked.id=mt.assignment_id AND COALESCE(asked.chat_origin_id,'')<>'')))`, []any{v.run}
}

// staleSidecarWrite is what an agent gets when its crew's sidecar does not say
// who is asking. Sidecars from before v0.1.0-rc.6 do not.
const staleSidecarWrite = "this action needs to know which agent asks for it, and this crew still runs a sidecar from an older version. Let its running work finish and start the crew again"

// agentWrite admits a change a crew's sidecar asks for only for a named agent
// run, and records that run once the change went through. The server's own calls
// carry no binding and pass. An empty action is recorded by next itself. What the crew may do is decided by next.
func (h *InternalHandler) agentWrite(action string, next http.HandlerFunc) http.Handler {
	return agentWriteHandler(func(w http.ResponseWriter, r *http.Request) {
		ws := InternalTokenWorkspaceFromContext(r.Context())
		if ws == "" {
			next(w, r)
			return
		}
		caller, ok := provenAgentCaller(r, h.internalToken)
		if !ok {
			replyError(w, http.StatusForbidden, staleSidecarWrite)
			return
		}
		rec := &statusWriter{ResponseWriter: w}
		next(rec, r.WithContext(context.WithValue(r.Context(), provenCallerKey{}, caller)))
		if rec.status >= 300 || action == "" {
			return // refused, or recorded by next
		}
		details, _ := json.Marshal(map[string]string{"run_id": caller.RunID})
		if _, err := h.db.ExecContext(context.WithoutCancel(r.Context()), `INSERT INTO crew_audit_log (id, workspace_id, action, from_crew_id, agent_id, details, created_at)
			VALUES (?, ?, ?, NULLIF(?,''), ?, ?, ?)`, generateCUID(), ws, action, InternalTokenCrewFromContext(r.Context()), caller.AgentID, string(details), time.Now().UTC().Format(time.RFC3339)); err != nil {
			h.logger.Warn("record agent action", "action", action, "error", err)
		}
	})
}

// agentWriteHandler marks a route that needs a named agent run.
type agentWriteHandler func(http.ResponseWriter, *http.Request)

func (f agentWriteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { f(w, r) }

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
