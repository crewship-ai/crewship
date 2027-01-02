package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/conversation"
)

const (
	notRunNotePrefix = "notrun-"
	// keptPromiseEndedPrefix is chatbridge's note that ends a promised answer.
	keptPromiseEndedPrefix = "credwait-notrun-"
)

// Keep the saved refusal in storage for resend admission and audit. In the
// transcript shown to the reader, only a durable reply and successful run for
// the exact saved trigger supersede that refusal.
func (s *Server) projectResolvedNotRun(ctx context.Context, chatID string, messages []conversation.Message) []conversation.Message {
	if s.db == nil {
		return messages
	}
	var runIDs []string
	seenNote := false
	for _, message := range messages {
		if message.Role == conversation.RoleSystem && strings.HasPrefix(message.ID, notRunNotePrefix) {
			seenNote = true
		}
		if seenNote && message.Role == conversation.RoleAssistant && message.RunID != "" {
			runIDs = append(runIDs, message.RunID)
		}
	}
	if len(runIDs) == 0 {
		return messages
	}
	ids, _ := json.Marshal(runIDs)
	rows, err := s.db.QueryContext(ctx, `
SELECT start.trace_id, json_extract(start.payload, '$.trigger_message_id')
FROM chats AS chat
CROSS JOIN (SELECT DISTINCT value FROM json_each(?)) AS run
JOIN journal_entries AS start ON start.id = 'run-start:' || run.value
WHERE chat.id = ?
  AND start.workspace_id = chat.workspace_id
  AND start.trace_id = run.value
  AND start.entry_type = 'run.started'
  AND CASE WHEN json_valid(start.payload) THEN
    json_extract(start.payload, '$.host_admitted') = 1
    AND json_extract(start.payload, '$.trigger_type') = 'USER'
    AND json_extract(start.payload, '$.chat_id') = chat.id
    AND json_type(start.payload, '$.trigger_message_id') = 'text'
  END
  AND EXISTS (
    SELECT 1 FROM journal_entries AS terminal
    WHERE terminal.workspace_id = start.workspace_id AND terminal.trace_id = start.trace_id
      AND terminal.agent_id = start.agent_id AND terminal.entry_type = 'run.completed'
  )`, string(ids), chatID)
	if err != nil {
		s.logger.Debug("resolve saved chat refusals", "chat_id", chatID, "error", err)
		return messages
	}
	defer rows.Close()
	triggers := make(map[string]string)
	for rows.Next() {
		var runID, trigger string
		if err := rows.Scan(&runID, &trigger); err != nil {
			s.logger.Debug("read resolved chat refusal", "chat_id", chatID, "error", err)
			return messages
		}
		if trigger != "" {
			triggers[runID] = trigger
		}
	}
	if err := rows.Err(); err != nil {
		s.logger.Debug("read resolved chat refusals", "chat_id", chatID, "error", err)
		return messages
	}
	if len(triggers) == 0 {
		return messages
	}
	resolved := make(map[string]bool, len(triggers))
	// Scan from the end so a reply only supersedes an earlier note.
	visible := make([]conversation.Message, 0, len(messages))
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		if trigger := triggers[message.RunID]; message.Role == conversation.RoleAssistant && trigger != "" {
			resolved[notRunNotePrefix+trigger] = true
			resolved[keptPromiseEndedPrefix+trigger] = true
		}
		if message.Role != conversation.RoleSystem || !resolved[message.ID] {
			visible = append(visible, message)
		}
	}
	slices.Reverse(visible)
	return visible
}
