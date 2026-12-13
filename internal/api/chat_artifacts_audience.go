package api

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"regexp"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// Chat v5 P6: may the Artifacts panel say "Only people in this chat and
// <crew> can open these."? Only when it is true for what the panel lists:
//
//   - Shared with <agent>: the agent's output files. Crew members and
//     workspace OWNERs/ADMINs can read them (callerReachesCrew on GET
//     /agents/{id}/files), so each such reader outside the crew must be in
//     this chat's audience.
//   - Made in this chat: the pages the client names (page_id, at most 10).
//     Each must be a private page (private_audience, no folder, no crew
//     owner) whose owner is in this chat's audience. Any other page keeps its
//     own sharing, which may reach further.
//
// Anything not proven gives audience_confirmed=false with the reasons, and
// the panel shows its neutral line.

const (
	artifactsAudienceMaxMembers = 500
	artifactsAudienceMaxPages   = 10
)

var artifactsAudiencePageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type chatArtifactsAudience struct {
	AudienceConfirmed bool   `json:"audience_confirmed"`
	CrewName          string `json:"crew_name"`
	// OutsideReaders counts workspace members outside the chat and the crew
	// who can open the agent's files; null when not counted.
	OutsideReaders *int     `json:"outside_readers"`
	Reasons        []string `json:"reasons"`
}

type ChatArtifactsAudienceHandler struct {
	db     *sql.DB
	logger *slog.Logger
}

func NewChatArtifactsAudienceHandler(db *sql.DB, logger *slog.Logger) *ChatArtifactsAudienceHandler {
	return &ChatArtifactsAudienceHandler{db: db, logger: logger}
}

// Audience serves GET /api/v1/chats/{chatId}/artifacts-audience.
func (h *ChatArtifactsAudienceHandler) Audience(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFromContext(ctx)
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	chatID := r.PathValue("chatId")
	workspaceID := WorkspaceIDFromContext(ctx)
	ok, err := chataudience.CanReadInWorkspace(ctx, h.db, chatID, user.ID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "artifacts audience: chat access", err)
		return
	}
	if !ok {
		replyError(w, http.StatusNotFound, "Chat not found")
		return
	}
	pageIDs := r.URL.Query()["page_id"]
	if len(pageIDs) > artifactsAudienceMaxPages {
		replyError(w, http.StatusBadRequest, "at most 10 page_id values")
		return
	}
	for _, id := range pageIDs {
		if !artifactsAudiencePageID.MatchString(id) {
			replyError(w, http.StatusBadRequest, "invalid page_id")
			return
		}
	}
	out := chatArtifactsAudience{Reasons: []string{}}
	var crewID, crewName sql.NullString
	err = h.db.QueryRowContext(ctx, `SELECT a.crew_id, cr.name FROM chats c JOIN agents a ON a.id = c.agent_id
		LEFT JOIN crews cr ON cr.id = a.crew_id AND cr.deleted_at IS NULL WHERE c.id = ? AND c.workspace_id = ?`, chatID, workspaceID).Scan(&crewID, &crewName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		replyInternalError(w, h.logger, "artifacts audience: crew", err)
		return
	}
	out.CrewName = crewName.String
	if !crewID.Valid || !crewName.Valid {
		out.Reasons = append(out.Reasons, "no_crew")
	}

	inChat := map[string]bool{}
	canReadChat := func(userID string) (bool, error) {
		if v, seen := inChat[userID]; seen {
			return v, nil
		}
		v, err := chataudience.CanReadInWorkspace(ctx, h.db, chatID, userID, workspaceID)
		inChat[userID] = v
		return v, err
	}

	// Agent files: readers outside the crew (OWNERs and ADMINs) who are not in the chat.
	rows, err := h.db.QueryContext(ctx, `SELECT wm.user_id FROM workspace_members wm
		WHERE wm.workspace_id = ? AND wm.access_mode = 'trusted' AND UPPER(wm.role) IN ('OWNER', 'ADMIN')
		  AND NOT EXISTS (SELECT 1 FROM crew_members cm WHERE cm.crew_id = ? AND cm.user_id = wm.user_id)
		ORDER BY wm.user_id LIMIT ?`, workspaceID, crewID.String, artifactsAudienceMaxMembers+1)
	if err != nil {
		replyInternalError(w, h.logger, "artifacts audience: members", err)
		return
	}
	var candidates []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			replyInternalError(w, h.logger, "artifacts audience: members", err)
			return
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		replyInternalError(w, h.logger, "artifacts audience: members", err)
		return
	}
	if err := rows.Close(); err != nil {
		replyInternalError(w, h.logger, "artifacts audience: members", err)
		return
	}
	if len(candidates) > artifactsAudienceMaxMembers {
		out.Reasons = append(out.Reasons, "too_many_members")
	} else {
		outside := 0
		for _, id := range candidates {
			in, err := canReadChat(id)
			if err != nil {
				replyInternalError(w, h.logger, "artifacts audience: member access", err)
				return
			}
			if !in {
				outside++
			}
		}
		out.OutsideReaders = &outside
		if outside > 0 {
			out.Reasons = append(out.Reasons, "agent_files_workspace_readable")
		}
	}

	// Pages named by the panel.
	for _, id := range pageIDs {
		var private bool
		var owner string
		err := h.db.QueryRowContext(ctx, `SELECT private_audience = 1 AND folder_id IS NULL AND owner_crew_id IS NULL, COALESCE(owner_user_id, '')
			FROM pages WHERE id = ? AND workspace_id = ? AND archived_at IS NULL`, id, workspaceID).Scan(&private, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			out.Reasons = append(out.Reasons, "page_unknown")
			continue
		}
		if err != nil {
			replyInternalError(w, h.logger, "artifacts audience: page", err)
			return
		}
		ownerIn := false
		if private && owner != "" {
			if ownerIn, err = canReadChat(owner); err != nil {
				replyInternalError(w, h.logger, "artifacts audience: page owner", err)
				return
			}
		}
		if !private || !ownerIn {
			out.Reasons = append(out.Reasons, "page_shared_beyond_chat")
		}
	}
	out.Reasons = dedupeStrings(out.Reasons)
	out.AudienceConfirmed = len(out.Reasons) == 0
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, out)
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
