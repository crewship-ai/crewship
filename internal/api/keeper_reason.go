package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/keeper"
)

// The entry of a decision records what the judge read. The run that asked can then
// be told the reason later. An entry of an earlier version does not say it, and its
// judge may have read another chat of the agent.
const (
	judgeReadField   = "judge_read"
	judgeReadRunChat = "run_chat"
	judgeReadNothing = "nothing"
)

// Why the judge read no conversation.
const (
	noChatAtAll      = "no_conversation"
	noChatUnreadable = "unreadable"
	noChatUnclear    = "unclear_origin"
	noChatDidNotFit  = "did_not_fit"
	noChatNotAsked   = "not_asked"
)

// judgeRecord is what the entry of a decision keeps about the judge: whether the
// conversation was in what it was given, if not why, and the setting of the
// operator that applied. It never leaves the server, see journal.KeeperFacts.
func judgeRecord(resp keeper.GatekeeperResponse, why string, from keeper.SecurityLevel) map[string]any {
	record := map[string]any{judgeReadField: judgeReadNothing, "judge_escalate_from": int(from)}
	switch {
	case resp.Conversation == keeper.ConversationShown:
		record[judgeReadField] = judgeReadRunChat
		return record
	case why != "":
	case resp.Conversation == keeper.ConversationLeftOut:
		why = noChatDidNotFit
	default:
		why = noChatNotAsked
	}
	record["judge_read_reason"] = why
	return record
}

// keeperRunChat is the chat a run was started in. It is empty when the start names
// none, and when it names a chat of another agent, as the start of an assignment
// does. named tells the two apart; it is also true when the run does not have
// exactly one start.
func (h *KeeperHandler) keeperRunChat(ctx context.Context, workspace, agent, run string) (named bool, chat string, err error) {
	var starts int
	err = h.db.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(NULLIF(p.chat,''))>0,COALESCE(MAX(c.id),'')
		FROM (SELECT workspace_id,agent_id,json_extract(CASE WHEN json_valid(payload) THEN payload ELSE '{}' END,'$.chat_id') AS chat FROM journal_entries
		  WHERE trace_id=? AND entry_type='run.started' AND workspace_id=? AND agent_id=?) p
		LEFT JOIN chats c ON c.id=p.chat AND c.workspace_id=p.workspace_id AND c.agent_id=p.agent_id`,
		run, workspace, agent).Scan(&starts, &named, &chat)
	if err != nil || starts != 1 {
		return true, "", err
	}
	return named, chat, nil
}

// keeperApprovalReason is what a retry with an approval is told. The person's note
// belongs to the run that asked for the approval.
func keeperApprovalReason(ap *consumedApproval, run string) string {
	said := fmt.Sprintf("human approval consumed (escalation %s)", ap.RequestID)
	if run != "" && run == ap.RunID {
		said += ": " + ap.Reason
	}
	return said
}

// keeperRequestWords reports whether the run that asks for the state of a request
// may read what the agent wrote and what it was answered. Only the live run that
// made the request may. A person's note answers that request; the judge's reason
// also needs the record that the judge read no other chat.
func (h *KeeperHandler) keeperRequestWords(ctx context.Context, requestID, run string) (intent, reason bool, err error) {
	if run == "" {
		return false, false, nil
	}
	var stored, workspace, agent, crew, resolvedBy string
	if err = h.db.QueryRowContext(ctx, `SELECT COALESCE(kr.requesting_run_id,''),a.workspace_id,kr.requesting_agent_id,kr.requesting_crew_id,COALESCE(kr.resolved_by_user_id,'')
		FROM keeper_requests kr JOIN agents a ON a.id=kr.requesting_agent_id WHERE kr.id=?`, requestID).Scan(&stored, &workspace, &agent, &crew, &resolvedBy); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return false, false, err
	}
	if stored != run {
		return false, false, nil
	}
	if err = validateKeeperRunTx(ctx, h.db, workspace, agent, crew, run); err != nil {
		if errors.Is(err, errKeeperRunScope) {
			err = nil
		}
		return false, false, err
	}
	if resolvedBy != "" {
		return true, true, nil
	}
	err = h.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entries WHERE workspace_id=? AND trace_id=? AND entry_type='keeper.decision'
		AND CASE WHEN json_valid(payload) THEN json_extract(payload,'$.request_id')=? AND json_extract(payload,'$.`+judgeReadField+`') IN (?,?) ELSE 0 END)`,
		workspace, run, requestID, judgeReadRunChat, judgeReadNothing).Scan(&reason)
	return true, reason, err
}
