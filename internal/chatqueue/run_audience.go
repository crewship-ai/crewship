package chatqueue

import (
	"context"
	"fmt"
	"strings"
)

// RunFileReader is a chat run as the run-file rule sees it.
type RunFileReader struct {
	// ChatID and AgentID are the run's own chat and agent.
	ChatID  string
	AgentID string
	// PersonID is the person whose live authority the run carries: the
	// sender of its trigger message. Empty: no person, so nothing of a
	// private chat beyond what the chat itself shares.
	PersonID string
	// Derived marks a run that only inherits the chat as its origin (an
	// assignment, a mission or a pipeline started from it). It reads none of
	// the chat's files.
	Derived bool
}

// RunFileAudience is the ONE decision of which chat attachments a run may
// read, as a SQL condition over `a` (attachments) and `c` (the attachment's
// chat, joined on a.chat_id and the workspace). Every path that hands a run a
// chat file applies it: the read and content doors and the list door
// (internal/api), the bridge's per-turn instructions and the native image and
// PDF bytes the host reads for Claude Code (internal/chatbridge), and the file
// count in the turn's prompt.
//
// A run reads the files of its own chat, as a turn of that chat with the
// chat's own agent, and:
//
//   - GROUP chat: any file of the chat (unchanged until the group-chat RBAC
//     work);
//   - SHARED chat — a private chat no person created (a mission chat, a
//     routine or webhook chat; only trusted workspace admins see it): like a
//     group chat, because every person who can write there reads the chat on
//     the same terms. The run's person already passed the chat's audience
//     (its live authority), so this admits nothing the person cannot see;
//   - PRIVATE chat started by the run's person: every file of the chat;
//   - PRIVATE chat started by someone else (a workspace admin can open and
//     write in a colleague's private chat): only the files the run's person
//     uploaded there, which covers every file the person attached to the
//     trigger message. The chat owner's files and the documents the agent
//     made there stay out (owner decision, 2026-12-17). The trigger message's
//     text is deliberately not a source: a sender can type another file's
//     reference into it.
//
// A future audience — an attachment the person shared with the crew — is one
// more OR branch here, and nowhere else.
//
// The rule decides what the server hands a run. A legacy row kept in the
// agent's output tree (storage 'output', before the blob store) is still a
// file in the crew container, which every run of the crew can open by path;
// this rule only keeps the bridge from naming it to a run that fails it.
func RunFileAudience(r RunFileReader) (string, []any) {
	if r.ChatID == "" || r.AgentID == "" || r.Derived {
		return "0", nil
	}
	return `(a.chat_id = ? AND c.agent_id = ? AND (
		c.visibility <> 'private'
		OR COALESCE(c.created_by, '') = ''
		OR (? <> '' AND (c.created_by = ? OR a.uploaded_by_user_id = ?))))`,
		[]any{r.ChatID, r.AgentID, r.PersonID, r.PersonID, r.PersonID}
}

// RunReadableAttachments returns which of ids — stored attachments of the
// reader's chat — RunFileAudience admits for the run.
func (l *AttachmentLookup) RunReadableAttachments(ctx context.Context, workspaceID string, r RunFileReader, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if l == nil || l.db == nil || len(ids) == 0 {
		return out, nil
	}
	if len(ids) > maxLookup {
		ids = ids[:maxLookup]
	}
	audience, audienceArgs := RunFileAudience(r)
	args := []any{workspaceID, workspaceID}
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, audienceArgs...)
	rows, err := l.db.QueryContext(ctx, `SELECT a.id FROM attachments a
		JOIN chats c ON c.id = a.chat_id AND c.workspace_id = a.workspace_id
		WHERE (? = '' OR a.workspace_id = ?) AND a.owner_type = 'chat' AND a.state = 'stored'
		  AND a.id IN (?`+strings.Repeat(",?", len(ids)-1)+`)
		  AND `+audience, args...)
	if err != nil {
		return nil, fmt.Errorf("check run attachments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("check run attachments: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}
