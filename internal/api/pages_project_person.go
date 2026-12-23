package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// runReachCrew: the run reached the page's source because its agent works in
// the crew that owns the page.
const runReachCrew = "crew"

const pageProjectPersonText = "The person you are working for may not edit this Page, so its source and unpublished draft are not read or changed for them. Its owner or a workspace admin can give them Edit."

// projectAgentRun is one live run of the agent that works for a person: they
// started it, it is a step of a routine they started, which routine names, or
// it was handed on from a run they started, which origin names.
// A run no person asked for (a schedule, a webhook) is unattended and acts with
// the crew's own authority, once the host's own record of its start proves it.
// A run that came from a person who can no longer be confirmed has no person
// and may do nothing.
type projectAgentRun struct {
	id, person, chat, origin, routine string
	// starter: person started the routine, rather than asked in a chat.
	starter bool
	// unattended: the host started this run and no person asked for it.
	unattended bool
}

// projectAgentRunSQL reads the agent's started runs that have no recorded end.
// Only a start the host admitted counts, the same proof runauthority.Resolve
// asks for.
// Such a run counts until the end recorded when it started (agent_run_ends);
// one without that record, only as long as the agent may run.
// Arguments: agent, workspace, oldest start, run id or empty for all of them, now.
const projectAgentRunSQL = `SELECT s.trace_id,s.payload,
 COALESCE((SELECT m.author_user_id FROM conversation_messages m WHERE json_valid(s.payload) AND m.id=json_extract(s.payload,'$.trigger_message_id') AND m.session_id=json_extract(s.payload,'$.chat_id')),'')
 FROM journal_entries s INDEXED BY idx_journal_agent_ts
 WHERE s.agent_id=?1 AND s.workspace_id=?2
  AND s.ts>=MIN(?3,COALESCE((SELECT MIN(j.ts) FROM agent_run_ends n CROSS JOIN journal_entries j INDEXED BY idx_journal_ws_trace ON j.workspace_id=n.workspace_id AND j.trace_id=n.run_id AND j.entry_type='run.started' WHERE n.agent_id=?1 AND n.ends_at>=?5),?3))
  AND COALESCE((SELECT n.ends_at>=?5 FROM agent_run_ends n WHERE n.run_id=s.trace_id AND n.workspace_id=s.workspace_id),s.ts>=?3)
  AND s.entry_type='run.started' AND s.trace_id IS NOT NULL AND (?4='' OR s.trace_id=?4)
  AND (s.actor_type='orchestrator' OR CASE WHEN json_valid(s.payload) THEN json_extract(s.payload,'$.host_admitted') END=1)
  AND NOT EXISTS(SELECT 1 FROM journal_entries e WHERE e.trace_id=s.trace_id AND e.workspace_id=s.workspace_id
   AND e.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop'))`

// projectAgentRuns answers which runs of the agent are live and which people
// they work for. run names the calling run when its token proved it: then only
// that run counts, and there is none once it has ended. Without one the caller
// may be any live run of the agent, so all of them are returned. No run at all
// means that nothing may be calling: a process left behind by an ended run is
// not a run.
func (h *PageHandler) projectAgentRuns(ctx context.Context, workspace, agent, run string) ([]projectAgentRun, error) {
	q := h.pageAuthReader(ctx)
	seconds := int64(1800)
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(MAX(timeout_seconds,0),0),1800) FROM agents WHERE id=?`, agent).Scan(&seconds); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read agent run limit: %w", err)
	}
	now := time.Now().UTC()
	oldest := tsformat.Format(now.Add(-time.Duration(seconds)*time.Second - pageQuestionRunMargin))
	read := func() (out []projectAgentRun, err error) {
		rows, err := q.QueryContext(ctx, projectAgentRunSQL, agent, workspace, oldest, run, tsformat.Format(now))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var r projectAgentRun
			var raw, author string
			if err := rows.Scan(&r.id, &raw, &author); err != nil {
				return nil, err
			}
			var payload struct {
				Chat   string `json:"chat_id"`
				Origin string `json:"chat_origin_id"`
				Human  *struct {
					User string `json:"user_id"`
				} `json:"human_authority"`
				Creator string `json:"created_by_user_id"`
				Missing bool   `json:"requester_authority_missing"`
			}
			if json.Unmarshal([]byte(raw), &payload) != nil {
				out = append(out, r)
				continue
			}
			r.chat, r.person, r.origin = payload.Chat, author, payload.Origin
			if payload.Human != nil {
				r.person = payload.Human.User
			}
			if r.person == "" && payload.Missing {
				r.person = payload.Creator
			}
			// Whoever started the routine counts beside the person its recipe
			// or trigger came from: each of them must be allowed.
			starter := runauthority.RoutineStarter([]byte(raw))
			if starter.UserID != "" {
				r.routine = starter.RoutineRunID
				out = append(out, projectAgentRun{id: r.id, person: starter.UserID, chat: r.chat, routine: r.routine, starter: true})
			}
			if r.person != "" || r.origin != "" || payload.Missing || starter.UserID == "" {
				out = append(out, r)
			}
		}
		return out, rows.Err()
	}
	// The rest is looked up after the rows are closed: ctx may carry a
	// transaction, which serves one statement at a time.
	settle := func(runs []projectAgentRun) ([]projectAgentRun, error) {
		for i := range runs {
			if runs[i].origin == "" {
				if runs[i].person == "" {
					var err error
					if runs[i].unattended, err = projectRunUnattended(ctx, q, workspace, agent, runs[i].id); err != nil {
						return nil, err
					}
				}
				continue
			}
			runs[i].person = ""
			from, err := runauthority.ValidateOrigin(ctx, q, runs[i].origin, agent, workspace)
			switch {
			case errors.Is(err, runauthority.ErrUnavailable), errors.Is(err, runauthority.ErrRequesterStale), errors.Is(err, runauthority.ErrIdentityMismatch):
				continue
			case err != nil:
				return nil, fmt.Errorf("read who asked for run: %w", err)
			}
			runs[i].person = from.HumanAuthority.UserID
			if from.ChatID != "" {
				runs[i].chat = from.ChatID
			}
		}
		// The same person twice for one run is one person.
		kept := runs[:0]
		for _, r := range runs {
			if n := len(kept); n > 0 && r.person != "" && kept[n-1].starter && kept[n-1].id == r.id && kept[n-1].person == r.person {
				kept[n-1].chat, kept[n-1].origin = r.chat, r.origin
				continue
			}
			kept = append(kept, r)
		}
		return kept, nil
	}
	out, err := read()
	if err != nil {
		return nil, err
	}
	return settle(out)
}

// projectRunUnattended reports whether the host's record of the run's start
// proves that no person asked for it.
func projectRunUnattended(ctx context.Context, q runauthority.Queryer, workspace, agent, run string) (bool, error) {
	authority, err := runauthority.Resolve(ctx, q, run, agent, workspace)
	switch {
	case errors.Is(err, runauthority.ErrUnavailable), errors.Is(err, runauthority.ErrRequesterStale), errors.Is(err, runauthority.ErrIdentityMismatch):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read how run started: %w", err)
	}
	return authority.HumanAuthority == nil && authority.ChatOriginID == "", nil
}

// errCodeNoLiveRun and pageNoLiveRunText refuse an agent's call that no live
// run of the agent stands behind.
const (
	errCodeNoLiveRun  = "no_live_run"
	pageNoLiveRunText = "This agent has no run in progress, so nothing was read or changed. Do this while the agent runs, from a chat or a routine."

	errCodeInvalidRunToken = "invalid_run_token"
	errCodeAgentNotInCrew  = "agent_not_in_crew"
	pageAgentNotInCrewText = "agent_id does not name an agent of the crew that makes this call, so nothing was read or changed."
)

// agentCallRefusal decides whether a call that writes a page comes from the
// host itself (a routine step, which only the host dispatches) or from a run,
// live now, of an agent of the calling crew. run is the run the call's token
// names, or empty.
func (h *PageHandler) agentCallRefusal(ctx context.Context, workspace, crew, agent, run string) (*pagePushRefusal, error) {
	if internalTokenIsMaster(ctx) {
		return nil, nil
	}
	if agent = strings.TrimSpace(agent); agent != "" {
		member, err := h.agentInCrew(ctx, workspace, crew, agent)
		if err != nil {
			return nil, err
		}
		if !member {
			return &pagePushRefusal{code: errCodeAgentNotInCrew, reason: pageAgentNotInCrewText}, nil
		}
		runs, err := h.projectAgentRuns(ctx, workspace, agent, run)
		if err != nil || len(runs) > 0 {
			return nil, err
		}
	}
	return &pagePushRefusal{code: errCodeNoLiveRun, reason: pageNoLiveRunText}, nil
}

// requireAgentCallLive answers the request when agentCallRefusal has one. It
// must not run inside a transaction: the refusal is recorded on another
// connection.
func (h *PageHandler) requireAgentCallLive(ctx context.Context, w http.ResponseWriter, workspace, crew, agent, run string) bool {
	refusal, err := h.agentCallRefusal(ctx, workspace, crew, agent, run)
	return h.agentCallMayGoOn(ctx, w, refusal, err, workspace, crew, agent)
}

// agentCallMayGoOn answers what agentCallRefusal said, unless the call may go on.
func (h *PageHandler) agentCallMayGoOn(ctx context.Context, w http.ResponseWriter, refusal *pagePushRefusal, err error, workspace, crew, agent string) bool {
	if err != nil {
		replyInternalError(w, h.logger, "read the agent's live run", err)
		return false
	}
	if refusal != nil {
		h.replyAgentCallRefused(ctx, w, refusal, "save", workspace, crew, agent)
	}
	return refusal == nil
}

// replyAgentCallRefused answers a refusal that carries a code, and records it:
// the caller is often a script nobody watches.
func (h *PageHandler) replyAgentCallRefused(ctx context.Context, w http.ResponseWriter, refusal *pagePushRefusal, operation, workspace, crew, agent string) {
	if h.logger != nil {
		h.logger.Warn("pages: an agent's call was refused", "code", refusal.code, "operation", operation,
			"workspace_id", workspace, "crew_id", crew, "agent_id", agent)
	}
	h.journalAgentCallRefused(ctx, refusal.code, operation, workspace, crew, agent)
	replyCode(w, http.StatusForbidden, refusal.code, refusal.reason)
}

// projectAgentCallingRun is the run the call's token names, or empty for a call
// without a token. A token that does not verify for this crew and agent answers
// the request: it is never treated as no token.
func (h *PageHandler) projectAgentCallingRun(w http.ResponseWriter, r *http.Request, workspace, crew, agent string) (string, bool) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if header == "" {
		return "", true
	}
	fields := strings.Fields(header)
	if len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") && h.artifactMasterToken != "" && crew != "" {
		tokenWorkspace, tokenAgent, run, ok := internaltoken.ValidateAgentRunToken(internaltoken.DeriveAgentRunKey(h.artifactMasterToken, workspace, crew), fields[1])
		if ok && tokenWorkspace == workspace && tokenAgent == agent {
			return run, true
		}
	}
	if internalTokenIsMaster(r.Context()) {
		return "", true
	}
	h.replyAgentCallRefused(r.Context(), w, &pagePushRefusal{code: errCodeInvalidRunToken, reason: "the agent run token does not belong to this crew and agent"},
		"token", workspace, crew, agent)
	return "", false
}

// projectAgentMay decides whether the agent may open or change this page's
// source for the people it works for: each of them edits the page themselves,
// or the agent made the page in the same chat or routine run and nobody has edited it since.
// A run that no person asked for has the crew's own authority. One of the runs
// must still be live.
func (h *PageHandler) projectAgentMay(ctx context.Context, actor *projectAgent, rec *pageRecord) (bool, error) {
	live := false
	for i := 0; i < len(actor.runs) && !live; i++ {
		if err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(`+projectAgentRunSQL+`)`, actor.AgentID, actor.WorkspaceID, "", actor.runs[i].id, tsformat.Format(time.Now())).Scan(&live); err != nil {
			return false, fmt.Errorf("read whether run is live: %w", err)
		}
	}
	if !live {
		return false, nil
	}
	for _, run := range actor.runs {
		if run.unattended {
			continue
		}
		if run.person == "" {
			return false, nil
		}
		var may, live bool
		var err error
		if run.starter {
			may, live, err = h.routineStarterMay(ctx, actor.WorkspaceID, run.id, run.person, rec, true)
		} else {
			may, live, err = h.runPersonMay(ctx, actor.WorkspaceID, run.person, rec, true)
		}
		if err != nil {
			return false, err
		}
		if may {
			continue
		}
		if !live {
			return false, nil
		}
		var made bool
		if err := h.pageAuthReader(ctx).QueryRowContext(ctx, projectMadeInChatSQL, rec.ID, actor.WorkspaceID, run.chat, actor.AgentID, run.id, run.origin, run.routine).Scan(&made); err != nil {
			return false, err
		}
		if !made {
			return false, nil
		}
	}
	return true, nil
}

// projectMadeInChatSQL: no person has authored the page, this agent did (or
// the setup agent, which is not recorded on a page it makes for another crew),
// and it did so for this chat or routine run, or for the request the work was handed on from.
// The record of the page's creation names the chat. A page without that record
// (an older sidecar) counts only when this was the agent's one live run at the
// moment the page was created: with two, nothing says which of them made it.
// Arguments: page, workspace, chat, agent, run, origin, routine run.
var projectMadeInChatSQL = `WITH mine(id) AS (
  SELECT ?5
  UNION SELECT c.trace_id FROM journal_entries c INDEXED BY idx_journal_run_started_chat
   WHERE ?3<>'' AND c.entry_type='run.started' AND json_valid(c.payload) AND json_extract(c.payload, '$.chat_id')=?3 AND c.trace_id IS NOT NULL
  UNION SELECT o.trace_id FROM journal_entries o
   WHERE ?6<>'' AND o.agent_id=?4 AND o.entry_type='run.started' AND json_valid(o.payload) AND json_extract(o.payload, '$.chat_origin_id')=?6 AND o.trace_id IS NOT NULL
  UNION SELECT s.trace_id FROM journal_entries s
   WHERE ?7<>'' AND s.agent_id=?4 AND s.entry_type='run.started' AND json_valid(s.payload) AND json_extract(s.payload, '$.host_admitted') AND json_extract(s.payload, '$.metadata.pipeline_run_id')=?7 AND s.trace_id IS NOT NULL),
 made(run,chat) AS (
  SELECT json_extract(a.metadata,'$.run_id'),json_extract(a.metadata,'$.chat_id') FROM audit_logs a
   WHERE a.entity_type='page' AND a.entity_id=?1 AND a.workspace_id=?2 AND a.action='` + auditActionAgentRunArtifactAccess + `'
    AND json_valid(a.metadata) AND json_extract(a.metadata,'$.operation')='create')
SELECT EXISTS(SELECT 1 FROM pages p
 WHERE p.id=?1 AND p.workspace_id=?2
  AND NOT EXISTS(SELECT 1 FROM page_versions v WHERE v.page_id=p.id AND (v.author_user_id IS NOT NULL OR v.author_agent_id<>?4))
  AND CASE WHEN EXISTS(SELECT 1 FROM made)
   THEN EXISTS(SELECT 1 FROM made WHERE run IN (SELECT id FROM mine) OR (?3<>'' AND chat=?3))
   ELSE EXISTS(` + projectRunAtCreationSQL + ` AND s.trace_id IN (SELECT id FROM mine))
    AND NOT EXISTS(` + projectRunAtCreationSQL + ` AND s.trace_id NOT IN (SELECT id FROM mine)) END)`

// projectRunAtCreationSQL reads the agent's runs that were live when page p was
// created. A run without a recorded end counts for a day.
const projectRunAtCreationSQL = `SELECT 1 FROM journal_entries s
   WHERE s.agent_id=?4 AND s.workspace_id=p.workspace_id AND s.entry_type='run.started' AND s.trace_id IS NOT NULL
    AND unixepoch(s.ts) BETWEEN unixepoch(p.created_at)-86400 AND unixepoch(p.created_at)
    AND NOT EXISTS(SELECT 1 FROM journal_entries e WHERE e.trace_id=s.trace_id AND e.workspace_id=s.workspace_id
     AND e.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')
     AND unixepoch(e.ts)<unixepoch(p.created_at))`

// recordProjectPageCreation records, in the page's own transaction, for whom
// and in which chat an agent made it. Only a run its token named is recorded.
func recordProjectPageCreation(ctx context.Context, tx *sql.Tx, workspace, crew, agent, pageID string, runs []projectAgentRun) error {
	for _, run := range runs {
		if run.person == "" {
			continue
		}
		a := &artifactRunAuthority{WorkspaceID: workspace, AgentID: agent, CrewID: crew, RunID: run.id, HumanUserID: run.person, ChatID: run.chat}
		if err := recordAgentRunArtifactAccess(ctx, tx, a, pageID, runReachCrew, "create"); err != nil {
			return err
		}
	}
	return nil
}

// admitProjectAgent checks the people the agent works for and records the
// access for each of them, in one transaction, before the source is opened.
func (h *PageHandler) admitProjectAgent(ctx context.Context, actor *projectAgent, rec *pageRecord, operation string) (bool, error) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if allowed, err := h.projectAgentMay(ctx, actor, rec); err != nil || !allowed {
		return false, err
	}
	for _, run := range actor.runs {
		if run.unattended {
			continue
		}
		a := &artifactRunAuthority{WorkspaceID: actor.WorkspaceID, AgentID: actor.AgentID, CrewID: actor.CrewID, RunID: run.id, HumanUserID: run.person, ChatID: run.chat}
		if err := recordAgentRunArtifactAccess(ctx, tx, a, rec.ID, runReachCrew, operation); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}
