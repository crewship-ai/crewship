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
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// runReachCrew: the run reached the page's source because its agent works in
// the crew that owns the page.
const runReachCrew = "crew"

const pageProjectPersonText = "The person you are working for may not edit this Page, so its source and unpublished draft are not read or changed for them. Its owner or a workspace admin can give them Edit."

// projectAgentRun is one live run of the agent that a person started. Runs
// without a person (a schedule, a webhook, a routine or another agent) are not
// here: they act with the crew's own authority.
type projectAgentRun struct {
	id, person, chat string
}

// projectAgentRunSQL reads the agent's started runs that have no recorded end.
// A run whose end was never recorded counts only as long as the agent may run.
// Arguments: agent, workspace, oldest start, run id or empty for all of them.
const projectAgentRunSQL = `SELECT s.trace_id,s.payload,
 COALESCE((SELECT m.author_user_id FROM conversation_messages m WHERE json_valid(s.payload) AND m.id=json_extract(s.payload,'$.trigger_message_id') AND m.session_id=json_extract(s.payload,'$.chat_id')),'')
 FROM journal_entries s
 WHERE s.agent_id=?1 AND s.workspace_id=?2 AND s.ts>=?3 AND s.entry_type='run.started' AND s.trace_id IS NOT NULL AND (?4='' OR s.trace_id=?4)
  AND NOT EXISTS(SELECT 1 FROM journal_entries e WHERE e.trace_id=s.trace_id AND e.workspace_id=s.workspace_id
   AND e.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop'))`

// projectAgentRuns answers which people the agent works for right now. run
// names the calling run when its token proved it. Without one the caller may
// be any live run of the agent, so all of them are returned.
func (h *PageHandler) projectAgentRuns(ctx context.Context, workspace, agent, run string) ([]projectAgentRun, error) {
	q := h.pageAuthReader(ctx)
	seconds := int64(1800)
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(MAX(timeout_seconds,0),0),1800) FROM agents WHERE id=?`, agent).Scan(&seconds); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read agent run limit: %w", err)
	}
	oldest := tsformat.Format(time.Now().UTC().Add(-time.Duration(seconds)*time.Second - pageQuestionRunMargin))
	read := func(run string) (out []projectAgentRun, found bool, err error) {
		rows, err := q.QueryContext(ctx, projectAgentRunSQL, agent, workspace, oldest, run)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var r projectAgentRun
			var raw, author string
			if err := rows.Scan(&r.id, &raw, &author); err != nil {
				return nil, false, err
			}
			found = true
			var payload struct {
				Chat   string `json:"chat_id"`
				Origin string `json:"chat_origin_id"`
				Human  *struct {
					User string `json:"user_id"`
				} `json:"human_authority"`
			}
			if json.Unmarshal([]byte(raw), &payload) != nil || payload.Origin != "" {
				continue
			}
			r.chat, r.person = payload.Chat, author
			if payload.Human != nil {
				r.person = payload.Human.User
			}
			if r.person != "" {
				out = append(out, r)
			}
		}
		return out, found, rows.Err()
	}
	if run != "" {
		if out, found, err := read(run); err != nil || found {
			return out, err
		}
	}
	out, _, err := read("")
	return out, err
}

// projectAgentCallingRun is the run a verified run token names, or empty.
func (h *PageHandler) projectAgentCallingRun(r *http.Request, workspace, crew, agent string) string {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") || h.artifactMasterToken == "" || crew == "" {
		return ""
	}
	tokenWorkspace, tokenAgent, run, ok := internaltoken.ValidateAgentRunToken(internaltoken.DeriveAgentRunKey(h.artifactMasterToken, workspace, crew), fields[1])
	if !ok || tokenWorkspace != workspace || tokenAgent != agent {
		return ""
	}
	return run
}

// projectAgentMay decides whether the agent may open or change this page's
// source for the people it works for: each of them edits the page themselves,
// or the agent made the page in the same chat and nobody has edited it since.
func (h *PageHandler) projectAgentMay(ctx context.Context, actor *projectAgent, rec *pageRecord) (bool, error) {
	for _, run := range actor.runs {
		role, err := h.liveContentHumanRole(ctx, actor.WorkspaceID, run.person)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if h.mayEditSpec(context.WithValue(ctx, ctxRole, role), actor.WorkspaceID, run.person, role, rec) {
			continue
		}
		if role == "" || run.chat == "" {
			return false, nil
		}
		var made bool
		if err := h.pageAuthReader(ctx).QueryRowContext(ctx, projectMadeInChatSQL, rec.ID, actor.WorkspaceID, run.chat, actor.AgentID).Scan(&made); err != nil {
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
// and it was created while this chat's agent was running. Arguments: page,
// workspace, chat, agent.
const projectMadeInChatSQL = `SELECT EXISTS(SELECT 1 FROM pages p
 WHERE p.id=?1 AND p.workspace_id=?2
  AND NOT EXISTS(SELECT 1 FROM page_versions v WHERE v.page_id=p.id AND (v.author_user_id IS NOT NULL OR v.author_agent_id<>?4))
  AND EXISTS(SELECT 1 FROM journal_entries s INDEXED BY idx_journal_run_started_chat
   WHERE s.entry_type='run.started' AND json_valid(s.payload) AND json_extract(s.payload, '$.chat_id')=?3
    AND s.workspace_id=p.workspace_id AND s.agent_id=?4 AND unixepoch(s.ts)<=unixepoch(p.created_at)
    AND NOT EXISTS(SELECT 1 FROM journal_entries e WHERE e.trace_id=s.trace_id AND e.workspace_id=s.workspace_id
     AND e.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')
     AND unixepoch(e.ts)<unixepoch(p.created_at))))`

// admitProjectAgent checks the people the agent works for and records the
// access for each of them, in one transaction, before the source is opened.
func (h *PageHandler) admitProjectAgent(ctx context.Context, actor *projectAgent, rec *pageRecord, operation string) (bool, error) {
	if len(actor.runs) == 0 {
		return true, nil
	}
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
		a := &artifactRunAuthority{WorkspaceID: actor.WorkspaceID, AgentID: actor.AgentID, CrewID: actor.CrewID, RunID: run.id, HumanUserID: run.person, ChatID: run.chat}
		if err := recordAgentRunArtifactAccess(ctx, tx, a, rec.ID, runReachCrew, operation); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}
