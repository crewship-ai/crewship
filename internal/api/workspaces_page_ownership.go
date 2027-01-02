package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	mapcopy "maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Custody metadata never includes private source, scene, spec or history.
type pageOwnershipSuccessor struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
	Email  string `json:"email"`
}
type pageOwnershipSummary struct {
	ID                 string                   `json:"id"`
	Slug               string                   `json:"slug"`
	Name               string                   `json:"name"`
	Type               string                   `json:"type"`
	OwnerUserID        string                   `json:"owner_user_id"`
	OwnerName          string                   `json:"owner_name"`
	EligibleSuccessors []pageOwnershipSuccessor `json:"eligible_successors"`
}

// Named wire DTOs keep the metadata-only contract explicit for callers and the
// audited OpenAPI catalog. Empty next_cursor is omitted at the end of a listing.
type WorkspacePageOwnershipSummary = pageOwnershipSummary
type WorkspacePageOwnershipSuccessor = pageOwnershipSuccessor
type WorkspacePageOwnershipListResponse struct {
	NextCursor string                          `json:"next_cursor,omitempty"`
	Pages      []WorkspacePageOwnershipSummary `json:"pages"`
}
type WorkspacePageOwnershipTransferRequest struct {
	ExpectedOwnerUserID string `json:"expected_owner_user_id"`
	SuccessorUserID     string `json:"successor_user_id"`
}
type WorkspacePageOwnershipError struct {
	Code  string `json:"code,omitempty"`
	Error string `json:"error"`
}

func pageOwnershipRows(ctx context.Context, q pageAuthQueryer, ws, owner, page string) ([]pageOwnershipSummary, error) {
	return pageOwnershipRowsAfter(ctx, q, ws, owner, page, "", -1, false)
}

// pageOwnershipCustodyRows is the custody API's view: like pageOwnershipRows,
// but a workbook appears only when workbookCustodySQL opens it to the actor.
func pageOwnershipCustodyRows(ctx context.Context, q pageAuthQueryer, ws, owner, page string) ([]pageOwnershipSummary, error) {
	return pageOwnershipRowsAfter(ctx, q, ws, owner, page, "", -1, true)
}

// Only departure conflict metadata uses an unrestricted row count; administrative
// eligibility listing always supplies a validated page size and reads one extra.
// custody restricts workbooks to the custody rule (workbookCustodySQL); the
// departure conflict itself keeps describing every unresolved output.
func pageOwnershipRowsAfter(ctx context.Context, q pageAuthQueryer, ws, owner, page, after string, limit int, custody bool) ([]pageOwnershipSummary, error) {
	predicate, kind, err := privatePageOwnershipSQL(ctx, q, "p")
	if err != nil {
		return nil, err
	}
	actor := privateAudienceActorID(ctx)
	custodyTerm, custodyArgs := "", []any{}
	if custody {
		custodyTerm, custodyArgs = workbookCustodySQL("p", kind, actor, time.Now())
		custodyTerm = " AND " + custodyTerm
	}
	args := append([]any{ws, owner, owner, page, page, actor}, custodyArgs...)
	args = append(args, after, after, limit)
	rows, err := q.QueryContext(ctx, `SELECT p.id,p.slug,p.name,`+kind+`,COALESCE(p.owner_user_id,''),COALESCE(u.full_name,'') FROM pages p LEFT JOIN users u ON u.id=p.owner_user_id WHERE p.workspace_id=? AND (?='' OR p.owner_user_id=?) AND (?='' OR p.id=?) AND `+predicate+` AND (p.private_audience=0 OR EXISTS(SELECT 1 FROM workspace_members am WHERE am.workspace_id=p.workspace_id AND am.user_id=? AND am.role='OWNER'))`+custodyTerm+` AND (?='' OR p.id>?) ORDER BY p.id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []pageOwnershipSummary{}
	for rows.Next() {
		var p pageOwnershipSummary
		if err := rows.Scan(&p.ID, &p.Slug, &p.Name, &p.Type, &p.OwnerUserID, &p.OwnerName); err != nil {
			return nil, err
		}
		p.EligibleSuccessors = []pageOwnershipSuccessor{}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (h *WorkspaceHandler) pageOwnershipActor(w http.ResponseWriter, r *http.Request, ph *PageHandler) (*AuthUser, bool) {
	user := UserFromContext(r.Context())
	agent, _ := pageGrantCallerIsAgent(r)
	if user == nil || agent || projectAgentFrom(r.Context()) != nil || r.Context().Value(artifactRunKey{}) != nil {
		replyError(w, 401, "human authentication required")
		return nil, false
	}
	// Custody listing exposes administrative member/contact metadata, so both
	// operations require the mutation route's canonical administrative scope.
	requiredScope := scopeForRoute("/api/v1/workspaces/{workspaceId}/page-ownership/{pageID}")
	if err := validateContentHumanCredential(r, ph.pageAuthReader(r.Context()), requiredScope); err != nil {
		if errors.Is(err, errContentCredentialScope) {
			replyError(w, 403, "current CLI scope required")
		} else {
			replyError(w, 401, "current human credential required")
		}
		return nil, false
	}
	role, err := ph.liveContentHumanRole(r.Context(), WorkspaceIDFromContext(r.Context()), user.ID)
	if err != nil || !canRole(role, "manage") {
		replyError(w, 403, "active trusted workspace administrator required")
		return nil, false
	}
	return user, true
}

// pageOwnershipCandidates deliberately uses canonical Page visibility, including
// folder and use-time grant issuer rights. Membership alone never adds access.
func pageOwnershipCandidates(ctx context.Context, ph *PageHandler, ws string, p pageOwnershipSummary) ([]pageOwnershipSuccessor, error) {
	rows, err := ph.pageAuthReader(ctx).QueryContext(ctx, `SELECT u.id,COALESCE(u.full_name,''),u.email FROM workspace_members m JOIN users u ON u.id=m.user_id WHERE m.workspace_id=? AND u.id!=? AND u.suspended_at IS NULL AND NOT EXISTS(SELECT 1 FROM workspace_members restricted WHERE restricted.user_id=u.id AND restricted.access_mode='restricted') ORDER BY u.id`, ws, p.OwnerUserID)
	if err != nil {
		return nil, err
	}
	candidates := []pageOwnershipSuccessor{}
	for rows.Next() {
		var c pageOwnershipSuccessor
		if err := rows.Scan(&c.UserID, &c.Name, &c.Email); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	rec, err := ph.loadPage(ctx, ws, p.Slug)
	if err != nil {
		return nil, err
	}
	out := []pageOwnershipSuccessor{}
	for _, c := range candidates {
		role, err := ph.liveContentHumanRole(ctx, ws, c.UserID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		viewerCtx := context.WithValue(ctx, ctxRole, role)
		viewer, err := ph.loadViewer(viewerCtx, ws, c.UserID)
		if err != nil {
			return nil, err
		}
		visible, err := ph.canSeePage(viewerCtx, ws, rec, nil, viewer)
		if err != nil {
			return nil, err
		}
		if visible || rec.PrivateAudience {
			out = append(out, c)
		}
	}
	return out, nil
}

type pageOwnershipCursor struct {
	Workspace string `json:"workspace"`
	Owner     string `json:"owner"`
	PageID    string `json:"page_id"`
}

func pageOwnershipPaging(r *http.Request, ws, owner string) (int, string, error) {
	limit := 25
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 100 {
			return 0, "", errors.New("limit must be between 1 and 100")
		}
		limit = value
	}
	raw := r.URL.Query().Get("cursor")
	if raw == "" {
		return limit, "", nil
	}
	if len(raw) > 1024 {
		return 0, "", errors.New("invalid ownership cursor")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, "", errors.New("invalid ownership cursor")
	}
	var cursor pageOwnershipCursor
	if err = json.Unmarshal(decoded, &cursor); err != nil || cursor.Workspace != ws || cursor.Owner != owner || cursor.PageID == "" || len(cursor.PageID) > 128 {
		return 0, "", errors.New("invalid ownership cursor for this workspace and owner filter")
	}
	return limit, cursor.PageID, nil
}

// ListPageOwnership returns metadata to human workspace administrators. It is
// separate from opening the private document and never returns document bytes.
func (h *WorkspaceHandler) ListPageOwnership(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		replyInternalError(w, h.logger, "begin custody listing", err)
		return
	}
	defer tx.Rollback()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	r = r.WithContext(ctx)
	ph := &PageHandler{db: h.db, logger: h.logger}
	if _, ok := h.pageOwnershipActor(w, r, ph); !ok {
		return
	}
	ws := WorkspaceIDFromContext(ctx)
	owner := strings.TrimSpace(r.URL.Query().Get("owner_user_id"))
	limit, after, err := pageOwnershipPaging(r, ws, owner)
	if err != nil {
		replyError(w, 400, err.Error())
		return
	}
	pages, err := pageOwnershipRowsAfter(ctx, tx, ws, owner, "", after, limit+1, true)
	nextCursor := ""
	if len(pages) > limit {
		pages = pages[:limit]
		raw, _ := json.Marshal(pageOwnershipCursor{Workspace: ws, Owner: owner, PageID: pages[len(pages)-1].ID})
		nextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	if err == nil {
		for i := range pages {
			pages[i].EligibleSuccessors, err = pageOwnershipCandidates(ctx, ph, ws, pages[i])
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		replyInternalError(w, h.logger, "list output custody", err)
		return
	}
	writeJSON(w, 200, WorkspacePageOwnershipListResponse{Pages: pages, NextCursor: nextCursor})
}

// TransferPageOwnership immediately transfers one output after explicit human
// selection. A writer fence orders all live authority checks with revocation.
func (h *WorkspaceHandler) TransferPageOwnership(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body WorkspacePageOwnershipTransferRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || strings.TrimSpace(body.ExpectedOwnerUserID) == "" || strings.TrimSpace(body.SuccessorUserID) == "" {
		replyError(w, 400, "expected_owner_user_id and successor_user_id are required")
		return
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		replyError(w, 400, "one JSON object required")
		return
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin custody transfer", err)
		return
	}
	defer tx.Rollback()
	ws := WorkspaceIDFromContext(r.Context())
	id := r.PathValue("pageID")
	if _, err = tx.ExecContext(r.Context(), `UPDATE pages SET id=id WHERE workspace_id=? AND id=?`, ws, id); err != nil {
		replyInternalError(w, h.logger, "custody writer fence", err)
		return
	}
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	r = r.WithContext(ctx)
	ph := &PageHandler{db: h.db, logger: h.logger}
	actor, ok := h.pageOwnershipActor(w, r, ph)
	if !ok {
		return
	}
	pages, err := pageOwnershipCustodyRows(ctx, tx, ws, "", id)
	if err != nil {
		replyInternalError(w, h.logger, "load output custody", err)
		return
	}
	if len(pages) != 1 {
		// A workspace OWNER is an audited reader of every output and may learn
		// why a workbook is not offered; anyone else gets no confirmation.
		if visible, err := pageOwnershipRows(ctx, tx, ws, "", id); err == nil && len(visible) == 1 && visible[0].Type == "workbook" {
			if role, err := ph.liveContentHumanRole(ctx, ws, actor.ID); err == nil && role == "OWNER" {
				replyError(w, 403, workbookCustodyRefusal)
				return
			}
		}
		replyError(w, 404, "output page not found")
		return
	}
	p := pages[0]
	if p.OwnerUserID != body.ExpectedOwnerUserID {
		writeJSON(w, 409, WorkspacePageOwnershipError{Error: "page ownership changed; refresh before transferring", Code: "owner_changed"})
		return
	}
	p.EligibleSuccessors, err = pageOwnershipCandidates(ctx, ph, ws, p)
	if err != nil {
		replyInternalError(w, h.logger, "resolve custody successor", err)
		return
	}
	eligible := false
	for _, c := range p.EligibleSuccessors {
		if c.UserID == body.SuccessorUserID {
			eligible = true
			break
		}
	}
	if !eligible {
		replyError(w, 403, "successor must be another active trusted workspace member with current page read access")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	// The UPDATE repeats the workbook custody rule (OWNER actor, owner no
	// longer live or departing) so no interleaving can widen it.
	_, pagesKind, err := privatePageOwnershipSQL(ctx, tx, "pages")
	if err != nil {
		replyInternalError(w, h.logger, "resolve output custody kind", err)
		return
	}
	selfTransfer := map[string]any{}
	if body.SuccessorUserID == actor.ID {
		before, err := ph.loadPage(ctx, ws, "@"+id)
		if err != nil {
			replyInternalError(w, h.logger, "read output before custody transfer", err)
			return
		}
		role, err := ph.liveContentHumanRole(ctx, ws, actor.ID)
		if err != nil {
			replyInternalError(w, h.logger, "read transferring administrator", err)
			return
		}
		if !ph.mayEditSpec(ctx, ws, actor.ID, role, before) {
			selfTransfer[auditActorGainsEdit], selfTransfer[auditActorEditVia] = true, actorEditViaTransfer
		}
	}
	// Clients and the public were let in by the owner before. The links end for good, so none of
	// them works again when the App returns to that person.
	notifyLinks, err := endClientLinksOfOwner(ctx, tx, h.journal, ws, id, actor.ID)
	if err != nil {
		replyInternalError(w, h.logger, "end client links of the previous owner", err)
		return
	}
	custodyTerm, custodyArgs := workbookCustodySQL("pages", pagesKind, actor.ID, time.Now())
	result, err := tx.ExecContext(ctx, `UPDATE pages SET owner_user_id=?,owner_crew_id=NULL,updated_at=? WHERE id=? AND workspace_id=? AND owner_user_id=? AND `+custodyTerm, append([]any{body.SuccessorUserID, now, id, ws, body.ExpectedOwnerUserID}, custodyArgs...)...)
	if err != nil {
		replyInternalError(w, h.logger, "transfer output custody", err)
		return
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		writeJSON(w, 409, WorkspacePageOwnershipError{Error: "page ownership changed; refresh before transferring", Code: "owner_changed"})
		return
	}
	// A workbook has no backup and its custody hands over write and delete
	// rights, so every transfer is audited with the transfer itself.
	if p.Type == "workbook" {
		record := map[string]any{"from_user_id": p.OwnerUserID, "to_user_id": body.SuccessorUserID}
		mapcopy.Copy(record, selfTransfer)
		metadata, _ := json.Marshal(record)
		if err = execOneRow(ctx, tx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,?,?,?,?)`, generateCUID(), ws, actor.ID, workbookCustodyTransferredAction, "page", id, string(metadata), tsformat.Format(time.Now())); err != nil {
			replyInternalError(w, h.logger, "audit workbook custody transfer", err)
			return
		}
	}
	transferred := map[string]any{"page_id": id, "from_user_id": p.OwnerUserID, "to_user_id": body.SuccessorUserID, "reason": "explicit_human_transfer"}
	mapcopy.Copy(transferred, selfTransfer)
	notifyTransfer, err := appendAuthorizationAudit(ctx, tx, h.journal, journal.Entry{
		WorkspaceID: ws, Type: entryPageOwnerTransferred, ActorType: journal.ActorUser, ActorID: actor.ID,
		Summary: "Private output ownership transferred", Payload: transferred,
	})
	if err != nil {
		replyInternalError(w, h.logger, "audit output custody transfer", err)
		return
	}
	// The Page identifies a subject with new custody news, not a once-only
	// event. Reopen its administrator card atomically; the journal below keeps
	// the history of every committed transfer.
	if err = inbox.UpsertTx(ctx, tx, h.logger, inbox.Item{
		WorkspaceID: ws,
		Kind:        pagesTransferInboxKind,
		SourceID:    id,
		TargetRole:  "ADMIN",
		Title:       "Output ownership explicitly transferred",
		BodyMD:      "A workspace administrator selected a human successor who already had read access. Private content and stored grant rows were preserved; effective access follows current Page permissions.",
		SenderType:  "system",
		SenderName:  "Pages",
		Payload:     map[string]any{"page_id": id, "page_slug": p.Slug, "from_user_id": p.OwnerUserID, "to_user_id": body.SuccessorUserID, "actor_user_id": actor.ID, "reason": "explicit_human_transfer"},
	}); err != nil {
		replyInternalError(w, h.logger, "record output custody notice", err)
		return
	}
	refreshed, err := pageOwnershipRows(ctx, tx, ws, "", id)
	if err != nil {
		replyInternalError(w, h.logger, "load transferred output", err)
		return
	}
	refreshed[0].EligibleSuccessors, err = pageOwnershipCandidates(ctx, ph, ws, refreshed[0])
	if err != nil {
		replyInternalError(w, h.logger, "resolve transferred output successors", err)
		return
	}
	if err = tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit output custody", err)
		return
	}
	notifyTransfer()
	notifyLinks()
	response := WorkspacePageOwnershipSummary(refreshed[0])
	writeJSON(w, 200, response)
}

const pageOwnershipHelp = "Ask a workspace administrator to resolve ownership. For Docs, Artifacts, Boards and Workbooks, review eligible readers with crewship workspace page-ownership list and select a human successor with crewship workspace page-ownership transfer, then retry."

func replyPageOwnershipConflict(w http.ResponseWriter, prefix string, e *ErrPagesNeedManualTransfer) {
	writeJSON(w, http.StatusConflict, pageOwnershipConflictPayload(prefix, e, true))
}

// Instance administration does not grant workspace Page visibility. Even an
// instance administrator who belongs to the workspace gets the same minimal
// contract; names and contacts belong in the workspace-authorized custody API.
func replyInstancePageOwnershipConflict(w http.ResponseWriter, e *ErrPagesNeedManualTransfer) {
	writeJSON(w, http.StatusConflict, pageOwnershipConflictPayload("cannot remove this member: ", e, false))
}

// The operation's admin floor may include instance administrators who cannot
// read workspace Pages. Only a separately verified workspace custodian may
// receive descriptive conflict metadata.
func pageOwnershipConflictPayload(prefix string, e *ErrPagesNeedManualTransfer, detailed bool) map[string]any {
	if detailed {
		return map[string]any{"error": prefix + strings.TrimPrefix(e.Error(), "cannot erase this user: "), "code": "page_ownership_transfer_required", "pages": e.OutputPages}
	}
	pages := make([]map[string]string, 0, len(e.PageIDs))
	for _, id := range e.PageIDs {
		pages = append(pages, map[string]string{"id": id})
	}
	return map[string]any{
		"error": prefix + "page ownership must be resolved first. " + pageOwnershipHelp,
		"code":  "page_ownership_transfer_required", "pages": pages,
	}
}
