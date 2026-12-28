package api

import (
	"context"
	"encoding/json"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// pipelineInvocationSource projects only this actual direct-human invocation.
// A recipe's inherited execution origin is authority, not a new chat question.
// The caller has already verified the optional run credential and existing
// CaptureOrigin admission. Missing legacy metadata affects projection only.
func pipelineInvocationSource(ctx context.Context, q runauthority.Queryer, run, agent, workspace string) (string, error) {
	var count int
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(payload),'') FROM journal_entries WHERE trace_id=? AND agent_id=? AND workspace_id=? AND entry_type='run.started'`, run, agent, workspace).Scan(&count, &raw); err != nil {
		return "", err
	}
	var source struct {
		TriggerType      string                `json:"trigger_type"`
		ChatOriginID     string                `json:"chat_origin_id"`
		ChatID           string                `json:"chat_id"`
		TriggerMessageID string                `json:"trigger_message_id"`
		HumanAuthority   *chataudience.Receipt `json:"human_authority"`
	}
	if count != 1 || json.Unmarshal([]byte(raw), &source) != nil || source.TriggerType != "USER" || source.ChatOriginID != "" || source.HumanAuthority == nil || source.ChatID == "" || source.TriggerMessageID == "" {
		return "", nil
	}
	receipt := source.HumanAuthority
	if receipt.WorkspaceID != workspace || receipt.AgentID != agent || receipt.ChatID != source.ChatID {
		return "", nil
	}
	live, err := chataudience.CaptureTrustedQuery(ctx, q, source.ChatID, receipt.UserID, receipt)
	if err != nil {
		return "", err
	}
	if live == nil {
		return "", nil
	}
	return run, nil
}

// routineRunOfAgentRun is the routine run whose step an agent run works on, or
// "" when it works on none. A routine called from a step has the audience of
// that run, not of the chat the calling routine was once written in.
func routineRunOfAgentRun(ctx context.Context, q runauthority.Queryer, run, agent, workspace string) (string, error) {
	var routineRun string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(c.pipeline_run_id),'') FROM journal_entries started
		JOIN chats c ON c.id=json_extract(started.payload,'$.chat_id') AND c.workspace_id=started.workspace_id
		WHERE started.trace_id=? AND started.agent_id=? AND started.workspace_id=? AND started.entry_type='run.started' AND json_valid(started.payload)`,
		run, agent, workspace).Scan(&routineRun)
	return routineRun, err
}
