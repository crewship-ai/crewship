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
// Runs no person asked for (a schedule, a webhook) are not here: they act with
// the crew's own authority. A run that came from a person who can no longer be
// confirmed has no person and may do nothing.
type projectAgentRun struct {
	id, person, chat, origin, routine string
	// starter: person started the routine, rather than asked in a chat.
	starter bool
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
				Creator string `json:"created_by_user_id"`
				Missing bool   `json:"requester_authority_missing"`
			}
			if json.Unmarshal([]byte(raw), &payload) != nil {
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
			if starter := runauthority.RoutineStarter([]byte(raw)); starter.UserID != "" {
				r.routine = starter.RoutineRunID
				out = append(out, projectAgentRun{id: r.id, person: starter.UserID, chat: r.chat, routine: r.routine, starter: true})
			}
			if r.person != "" || r.origin != "" || payload.Missing {
				out = append(out, r)
			}
		}
		return out, found, rows.Err()
	}
	// The origin is looked up after the rows are closed: ctx may carry a
	// transaction, which serves one statement at a time.
	settle := func(runs []projectAgentRun) ([]projectAgentRun, error) {
		for i := range runs {
			if runs[i].origin == "" {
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
	if run != "" {
		out, found, err := read(run)
		if err != nil {
			return nil, err
		}
		if found {
			return settle(out)
		}
	}
	out, _, err := read("")
	if err != nil {
		return nil, err
	}
	return settle(out)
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
// or the agent made the page in the same chat or routine run and nobody has edited it since.
func (h *PageHandler) projectAgentMay(ctx context.Context, actor *projectAgent, rec *pageRecord) (bool, error) {
	for _, run := range actor.runs {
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
