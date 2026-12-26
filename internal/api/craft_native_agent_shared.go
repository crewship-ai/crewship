package api

import (
	"context"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// Documents the owner shared with one agent in Share (page_grants, subject
// agent). In the owner's own private chat that agent finds and reads them with
// Read, Propose or Edit and changes them with Edit. A private document stays
// private (pages_private_agent.go). The grant is the whole
// right: only its live state counts, and it is read again on every call and in
// the transaction that saves.

// craftSharedDocument is one of them; Write: the agent may change it directly.
type craftSharedDocument struct {
	craftCreatedDocument
	Write bool
	// Private: it stays its owner's private document (pages_private_agent.go).
	Private bool
}

// craftSharedDocuments lists what human shared with agent, newest first. page
// narrows it to one. The caller has checked that this is about human's own
// private chat with the agent (craftSharedOfRun for a run).
func (h *PageHandler) craftSharedDocuments(ctx context.Context, workspace, human, agent, page string) ([]craftSharedDocument, error) {
	q := h.pageAuthReader(ctx)
	rows, err := q.QueryContext(ctx, `SELECT p.id,p.name,d.application_id,p.private_audience,EXISTS(SELECT 1 FROM crew_shared_documents s WHERE s.page_id=p.id AND s.workspace_id=p.workspace_id)
 FROM pages p JOIN craft_native_documents d ON d.page_id=p.id AND d.workspace_id=p.workspace_id
 WHERE p.workspace_id=? AND p.owner_user_id=? AND p.owner_crew_id IS NULL AND (p.private_audience=0 OR p.folder_id IS NULL) AND p.archived_at IS NULL AND (?='' OR p.id=?)
  AND EXISTS(SELECT 1 FROM page_grants g WHERE g.page_id=p.id AND g.subject_type='agent' AND g.subject_id=? AND g.level IN ('read','propose','write') AND g.retired_at IS NULL)
 ORDER BY p.updated_at DESC,p.id LIMIT 200`, workspace, human, page, page, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []craftSharedDocument
	for rows.Next() {
		var d craftSharedDocument
		var crew bool
		if err := rows.Scan(&d.PageID, &d.Name, &d.App, &d.Private, &crew); err != nil {
			return nil, err
		}
		d.Shared = !d.Private
		// A crew's document takes proposals only (checkDirectMandate).
		d.Write = !crew
		found = append(found, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []craftSharedDocument
	for _, d := range found {
		read := h.agentGrants
		if d.Private {
			read = h.privateAgentGrants
		}
		grants, err := read(ctx, workspace, &pageRecord{ID: d.PageID, OwnerUserID: human, PrivateAudience: d.Private}, agent)
		if err != nil {
			return nil, err
		}
		may, edit := false, false
		for _, g := range grants {
			switch g.Level {
			case pageGrantWrite:
				may, edit = true, true
			case pageGrantRead, pageGrantPropose:
				may = true
			}
		}
		if d.Write = d.Write && edit; may {
			out = append(out, d)
		}
	}
	return out, nil
}

// craftShareOpensEdits: giving the agent Edit in Share would let it change
// human's own document. Not so for a document of a crew, which takes proposals
// only, or for a private one in a folder.
func (h *PageHandler) craftShareOpensEdits(ctx context.Context, workspace, human string, rec *pageRecord) (bool, error) {
	if rec == nil || rec.OwnerUserID != human || rec.OwnerCrewID != "" || rec.PrivateAudience && rec.FolderID != "" {
		return false, nil
	}
	var crew bool
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crew_shared_documents WHERE page_id=? AND workspace_id=?)`, rec.ID, workspace).Scan(&crew)
	return err == nil && !crew, err
}

func (h *PageHandler) craftSharedOfRun(ctx context.Context, a *artifactRunAuthority, page string) ([]craftSharedDocument, error) {
	if !h.ownerChatRun(ctx, a) {
		return nil, nil
	}
	return h.craftSharedDocuments(ctx, a.WorkspaceID, a.HumanUserID, a.AgentID, page)
}

// craftSharedMayChange: the grant is Edit now, the person did not turn off the
// agent's edits of a document it created here, and did not send this message
// with the document open and "Allow agent edits" off.
func (h *PageHandler) craftSharedMayChange(ctx context.Context, a *artifactRunAuthority, page string) (bool, error) {
	shared, err := h.craftSharedOfRun(ctx, a, page)
	if err != nil || len(shared) != 1 || !shared[0].Write {
		return false, err
	}
	created, err := craftCreatedOfRun(ctx, h.pageAuthReader(ctx), a, page)
	if err != nil || len(created) == 1 && created[0].EditsOff {
		return false, err
	}
	var off bool
	err = h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_message_documents d WHERE d.message_id=? AND d.workspace_id=? AND d.page_id=? AND d.source=?)
 AND NOT EXISTS(SELECT 1 FROM artifact_run_scope s WHERE s.run_id=? AND s.workspace_id=? AND s.page_id=?)`,
		a.MessageID, a.WorkspaceID, page, runauthority.PageQuestionSource, a.RunID, a.WorkspaceID, page).Scan(&off)
	return err == nil && !off, err
}
