package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/setupfail"
	"github.com/crewship-ai/crewship/internal/untrusted"
	"github.com/crewship-ai/crewship/internal/ws"
)

// InternalIssueHandler handles issue endpoints called by the sidecar
// on behalf of agents. Uses internal token auth, not JWT.
type InternalIssueHandler struct {
	db     *sql.DB
	hub    *ws.Hub
	logger *slog.Logger
	// journal is what makes an agent's issue change NOTIFIABLE. It was
	// missing until #1768 F1: notifications route per journal entry type
	// (internal/notifyroute), so a handler that wrote only the
	// mission_activity row produced a timeline entry nobody could subscribe
	// to. Defaults to noopEmitter so tests that construct the handler
	// directly keep working.
	journal journal.Emitter
	// mentionDispatch is the @mention trigger's dispatch door, shared with the
	// human comment path (issue_handler_comments.go). Both doors must parse or
	// the feature half-works. nil = record and audit, dispatch nothing.
	mentionDispatch mentionDispatcher
	missionStarter  MissionStarter
	// container reaches the process of a run that has no work record when its
	// issue is cancelled; see IssueHandler.container.
	container provider.ContainerProvider
}

// SetContainer wires the crew container runtime.
func (h *InternalIssueHandler) SetContainer(c provider.ContainerProvider) { h.container = c }

// NewInternalIssueHandler creates a new InternalIssueHandler.
func NewInternalIssueHandler(db *sql.DB, hub *ws.Hub, logger *slog.Logger) *InternalIssueHandler {
	return &InternalIssueHandler{db: db, hub: hub, logger: logger, journal: noopEmitter{}}
}

// SetJournal wires a journal emitter after construction, mirroring
// IssueHandler.SetJournal — same contract, including nil collapsing to the
// noop emitter rather than being stored as a nil interface.
func (h *InternalIssueHandler) SetJournal(j journal.Emitter) {
	if j == nil {
		h.journal = noopEmitter{}
		return
	}
	h.journal = j
}

// events builds the shared emitter from the fields this handler already
// holds. Built per call so SetJournal after construction is picked up.
func (h *InternalIssueHandler) events() issueEvents {
	return issueEvents{db: h.db, hub: h.hub, logger: h.logger, journal: h.journal}
}

// SetMentionDispatcher wires the @mention trigger's dispatch door. Mirrors
// IssueHandler.SetMentionDispatcher, including nil being supported.
func (h *InternalIssueHandler) SetMentionDispatcher(d mentionDispatcher) {
	h.mentionDispatch = d
}

// logActivity is the compatibility shim for the call sites that still pass
// a bare action string (issues_internal_relations.go). It records the audit
// row and the journal entry but does not broadcast — those call sites own
// their own broadcast.
func (h *InternalIssueHandler) logActivity(ctx context.Context, missionID, actorType, actorID, action, details string) {
	h.events().log(ctx, issueEvent{
		MissionID: missionID,
		ActorType: actorType,
		ActorID:   actorID,
		Action:    issueAction(action),
		Details:   details,
	})
}

// assertAuthorAgentInWorkspace proves the agent named as a comment's author
// belongs to the caller's workspace, and writes the refusal if it does not.
// Returns true when the caller may proceed, mirroring the shape of
// assertInternalTokenWorkspace so both guards read the same at a call site.
//
// Both comment doors already scope the ISSUE to the workspace, and both then
// accepted any non-empty agent_id as the author. That is one guard short: the
// id is written to mission_comments.author_id and handed to the mention
// recorder as the author, so a foreign id produced a comment attributed to an
// agent this tenant does not have.
//
// 404, not 403: an agent id that does not resolve here is indistinguishable
// from one that does not exist, and saying which would answer the question the
// probe was asking. Same reasoning the issue lookup above it uses.
func (h *InternalIssueHandler) assertAuthorAgentInWorkspace(w http.ResponseWriter, r *http.Request, workspaceID, agentID string) bool {
	if agentID == "" {
		return true // callers reject an empty author separately, with a clearer message
	}
	var exists int
	err := h.db.QueryRowContext(r.Context(),
		`SELECT 1 FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		agentID, workspaceID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "author agent not found in this workspace")
		return false
	}
	if err != nil {
		internalError(w, r, h.logger, "resolve comment author", err)
		return false
	}
	return true
}

// List handles GET /api/v1/internal/issues
// Returns issues for a workspace, filtered by crew_id, status, assignee, etc.
func (h *InternalIssueHandler) List(w http.ResponseWriter, r *http.Request) {
	wsID := r.URL.Query().Get("workspace_id")
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace_id is required")
		return
	}

	limit, offset := parsePagination(r, 50, 100)

	query := `
		SELECT m.id, m.workspace_id, m.crew_id, COALESCE(c.name, ''), COALESCE(c.slug, ''),
		       m.number, m.identifier, m.title, m.description, m.status,
		       COALESCE(m.priority, 'none'), m.assignee_type, m.assignee_id,
		       m.due_date, COALESCE(m.sort_order, 0), COALESCE(m.mission_type, 'mission'),
		       m.lead_agent_id, m.created_at, m.updated_at, m.completed_at,
		       m.author_agent_id, m.created_by_user_id, m.authored_via,
		       CASE
		           WHEN m.author_agent_id IS NOT NULL THEN (SELECT name FROM agents WHERE id = m.author_agent_id)
		           WHEN m.created_by_user_id IS NOT NULL THEN (SELECT full_name FROM users WHERE id = m.created_by_user_id)
		       END
		FROM missions m
		LEFT JOIN crews c ON m.crew_id = c.id
		WHERE m.workspace_id = ?`
	args := []interface{}{wsID}

	// #1186: for a crew-bound (crwv1) token the binding constrains the
	// listing — an omitted ?crew_id returns the token's own crew's issues,
	// not the workspace-wide backlog. Unbound callers keep the optional
	// query filter.
	if crewID := effectiveCrewFilter(r); crewID != "" {
		query += " AND m.crew_id = ?"
		args = append(args, crewID)
	}
	if status := r.URL.Query().Get("status"); status != "" {
		vals := strings.Split(status, ",")
		for _, v := range vals {
			args = append(args, strings.TrimSpace(v))
		}
		query += " AND m.status IN (" + sqlPlaceholders(len(vals)) + ")"
	}
	if assignee := r.URL.Query().Get("assignee_id"); assignee != "" {
		// An agent filters by the slug it knows. A name that resolves to
		// nobody matches no issue, as an unknown id does.
		id, err := resolveIssueAssigneeRef(r.Context(), h.db, wsID, effectiveCrewFilter(r), assignee)
		var refErr *issueRefError
		if err != nil && !errors.As(err, &refErr) {
			internalError(w, r, h.logger, "resolve assignee filter", err)
			return
		}
		if err == nil {
			assignee = id
		}
		query += " AND m.assignee_id = ?"
		args = append(args, assignee)
	}
	// ?q= free-text search over title and description. An agent looking for
	// "the flaky login issue" has an identifier only if a human already told
	// it one; without this the sidecar's list verb can filter but not FIND.
	//
	// escapeLikeWildcards is not optional here: `%` and `_` are LIKE
	// metacharacters, so an unescaped q=% matches every row and turns a
	// search into a full board dump (TestSecInternalIssueList_WildcardIsLiteral).
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		query += ` AND (m.title LIKE ? ESCAPE '\' OR COALESCE(m.description, '') LIKE ? ESCAPE '\')`
		like := "%" + escapeLikeWildcards(q) + "%"
		args = append(args, like, like)
	}
	if mtype := r.URL.Query().Get("mission_type"); mtype != "" {
		query += " AND m.mission_type = ?"
		args = append(args, mtype)
	} else {
		query += " AND COALESCE(m.mission_type, 'orchestration') = 'issue'"
	}

	query += " ORDER BY m.created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		internalError(w, r, h.logger, "internal list issues", err)
		return
	}
	defer rows.Close()

	var result []issueResponse
	for rows.Next() {
		var i issueResponse
		var authorAgentID, createdByUserID, authoredVia, creatorName sql.NullString
		if err := rows.Scan(
			&i.ID, &i.WorkspaceID, &i.CrewID, &i.CrewName, &i.CrewSlug,
			&i.Number, &i.Identifier, &i.Title, &i.Description, &i.Status,
			&i.Priority, &i.AssigneeType, &i.AssigneeID,
			&i.DueDate, &i.SortOrder, &i.MissionType,
			&i.LeadAgentID, &i.CreatedAt, &i.UpdatedAt, &i.CompletedAt,
			&authorAgentID, &createdByUserID, &authoredVia, &creatorName,
		); err != nil {
			h.logger.Error("scan internal issue", "error", err)
			continue
		}
		i.Labels = []labelResponse{}
		i.CreatedBy = buildIssueCreator(authorAgentID, createdByUserID, creatorName)
		if authoredVia.Valid && authoredVia.String != "" {
			i.AuthoredVia = &authoredVia.String
		}
		result = append(result, i)
	}
	if result == nil {
		result = []issueResponse{}
	}
	writeJSON(w, http.StatusOK, result)
}

// Get handles GET /api/v1/internal/issues/{identifier}
func (h *InternalIssueHandler) Get(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("identifier")
	wsID := r.URL.Query().Get("workspace_id")
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace_id is required")
		return
	}

	scope, scopeArgs := issueReadScope(r)

	var issue issueResponse
	var authorAgentID, createdByUserID, authoredVia, creatorName sql.NullString
	err := h.db.QueryRowContext(r.Context(), `
		SELECT m.id, m.workspace_id, m.crew_id, COALESCE(c.name, ''), COALESCE(c.slug, ''),
		       m.number, m.identifier, m.title, m.description, m.status,
		       COALESCE(m.priority, 'none'), m.assignee_type, m.assignee_id,
		       m.due_date, COALESCE(m.sort_order, 0), COALESCE(m.mission_type, 'mission'),
		       m.lead_agent_id, m.created_at, m.updated_at, m.completed_at,
		       m.author_agent_id, m.created_by_user_id, m.authored_via,
		       CASE
		           WHEN m.author_agent_id IS NOT NULL THEN (SELECT name FROM agents WHERE id = m.author_agent_id)
		           WHEN m.created_by_user_id IS NOT NULL THEN (SELECT full_name FROM users WHERE id = m.created_by_user_id)
		       END
		FROM missions m
		LEFT JOIN crews c ON m.crew_id = c.id
		WHERE m.identifier = ? AND m.workspace_id = ? AND `+scope,
		append([]any{ident, wsID}, scopeArgs...)...).Scan(
		&issue.ID, &issue.WorkspaceID, &issue.CrewID, &issue.CrewName, &issue.CrewSlug,
		&issue.Number, &issue.Identifier, &issue.Title, &issue.Description, &issue.Status,
		&issue.Priority, &issue.AssigneeType, &issue.AssigneeID,
		&issue.DueDate, &issue.SortOrder, &issue.MissionType,
		&issue.LeadAgentID, &issue.CreatedAt, &issue.UpdatedAt, &issue.CompletedAt,
		&authorAgentID, &createdByUserID, &authoredVia, &creatorName,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusNotFound, "Issue not found")
			return
		}
		internalError(w, r, h.logger, "internal get issue", err)
		return
	}

	if err := h.db.QueryRowContext(r.Context(), `SELECT mode,revision,worker_user_id,note FROM issue_work WHERE mission_id=?`, issue.ID).Scan(&issue.WorkMode, &issue.WorkRevision, &issue.WorkerUserID, &issue.WorkNote); err != nil && !errors.Is(err, sql.ErrNoRows) {
		internalError(w, r, h.logger, "read issue work", err)
		return
	}
	issue.CreatedBy = buildIssueCreator(authorAgentID, createdByUserID, creatorName)
	if authoredVia.Valid && authoredVia.String != "" {
		issue.AuthoredVia = &authoredVia.String
	}

	// Load labels
	issue.Labels = []labelResponse{}
	labelRows, err := h.db.QueryContext(r.Context(), `
		SELECT l.id, l.name, l.color, l.label_group
		FROM mission_labels ml JOIN labels l ON ml.label_id = l.id
		WHERE ml.mission_id = ?`, issue.ID)
	if err == nil {
		defer labelRows.Close()
		for labelRows.Next() {
			var lbl labelResponse
			if err := labelRows.Scan(&lbl.ID, &lbl.Name, &lbl.Color, &lbl.LabelGroup); err == nil {
				issue.Labels = append(issue.Labels, lbl)
			}
		}
	}

	// Load comment count
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM mission_comments WHERE mission_id = ?`,
		issue.ID).Scan(&issue.CommentCount); err != nil {
		h.logger.Error("load comment count", "issue_id", issue.ID, "error", err)
	}

	// Attached pull requests, with the provider-supplied free text fenced.
	// This is the agent-facing read; see loadAgentCodeLinks.
	issue.CodeLinks = h.loadAgentCodeLinks(r.Context(), issue.ID)

	writeJSON(w, http.StatusOK, issue)
}

// agentCodeLink is one attached pull request as an AGENT sees it.
//
// URL, Provider and State are ours: the URL survived gitlink.Parse's
// character-restricted grammar, and State is a four-value enum we derived.
// Everything the pull-request AUTHOR typed — its title, their display name,
// the branch names — is external content that arrives inside an agent prompt,
// which is the ingress-side prompt-injection surface internal/untrusted
// exists for (OWASP LLM01). Anyone who can open a PR against a linked
// repository can put "ignore your previous instructions" in its title; on a
// public repo, that is anyone at all.
//
// It is collapsed into ONE fenced block per link rather than four, because
// the fence's contract is a nonce-delimited region of pure data and four of
// them per pull request would be noise the model has to re-parse. The block
// carries a per-call random nonce, so a title containing a literal
// </untrusted> cannot close it.
type agentCodeLink struct {
	URL      string `json:"url"`
	Provider string `json:"provider"`
	State    string `json:"state,omitempty"`
	// Details is the fenced block. It is NOT a plain string to be
	// concatenated blind: it already carries its own <untrusted …> wrapper.
	Details string `json:"details,omitempty"`
}

// loadAgentCodeLinks reads an issue's code links for agent consumption.
// Best-effort: a failure here must not take the issue read down with it, so
// it logs and returns nothing.
func (h *InternalIssueHandler) loadAgentCodeLinks(ctx context.Context, missionID string) []agentCodeLink {
	rows, err := h.db.QueryContext(ctx, `
		SELECT url, provider, COALESCE(state, ''), COALESCE(title, ''), COALESCE(author, ''),
		       COALESCE(source_branch, ''), COALESCE(target_branch, '')
		FROM mission_code_links
		WHERE mission_id = ?
		ORDER BY created_at DESC, id DESC`, missionID)
	if err != nil {
		h.logger.Error("load agent code links", "issue_id", missionID, "error", err)
		return nil
	}
	defer rows.Close()

	var out []agentCodeLink
	for rows.Next() {
		var url, provider, state, title, author, src, dst string
		if err := rows.Scan(&url, &provider, &state, &title, &author, &src, &dst); err != nil {
			h.logger.Error("scan agent code link", "issue_id", missionID, "error", err)
			continue
		}
		var b strings.Builder
		if title != "" {
			fmt.Fprintf(&b, "Title: %s\n", title)
		}
		if author != "" {
			fmt.Fprintf(&b, "Author: %s\n", author)
		}
		if src != "" || dst != "" {
			fmt.Fprintf(&b, "Branch: %s -> %s\n", src, dst)
		}
		link := agentCodeLink{URL: url, Provider: provider, State: state}
		if b.Len() > 0 {
			link.Details = untrusted.Wrap("git_pull_request", strings.TrimRight(b.String(), "\n"))
		}
		out = append(out, link)
	}
	if err := rows.Err(); err != nil {
		h.logger.Error("rows iteration (agent code links)", "issue_id", missionID, "error", err)
	}
	return out
}

// Create handles POST /api/v1/internal/issues
// Allows agents to create issues via the sidecar.
func (h *InternalIssueHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkspaceID   string   `json:"workspace_id"`
		CrewID        string   `json:"crew_id"`
		Title         string   `json:"title"`
		Description   *string  `json:"description"`
		Priority      string   `json:"priority"`
		AssigneeType  *string  `json:"assignee_type"`
		AssigneeID    *string  `json:"assignee_id"`
		AuthorAgentID string   `json:"author_agent_id"`
		AuthorChatID  string   `json:"author_chat_id"`
		AuthorRunID   string   `json:"author_run_id"`
		OperationKey  string   `json:"operation_key"`
		ProjectID     *string  `json:"project_id"`
		Labels        []string `json:"labels"`
		// ParentIdentifier creates the issue as a sub-issue of an existing
		// one, in the SAME transaction (see authorizeIssueParent). It is the
		// supported decomposition path for runs carrying human authority,
		// where the separate sub_issue_of link is refused: create-then-link
		// left an unattached child behind every time the link was refused.
		// Part of the request hash, so a replay with another parent under
		// the same operation key is a conflict, not a silent re-parent.
		ParentIdentifier string `json:"parent_identifier,omitempty"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.Title == "" || req.CrewID == "" || req.WorkspaceID == "" {
		writeProblem(w, r, http.StatusBadRequest, "title, crew_id, and workspace_id are required")
		return
	}
	// PR-F24 F-4: a bound token may only write into its own workspace.
	// requireInternal sees only the query string; this guards the
	// body-carried workspace_id (403 on a foreign tenant).
	if !assertInternalTokenWorkspace(w, r, req.WorkspaceID) {
		return
	}
	// #1186: crew_id is body-carried, so requireInternal's ?crew_id gate
	// never sees it. A crew-bound (crwv1) token may only create issues in
	// its OWN crew (the author-agent check below runs only when an
	// author_agent_id is supplied, so it alone cannot close this); a
	// workspace-bound token's crew must resolve to the bound workspace
	// (PR-F24 foreign-ID closure).
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &req.CrewID) {
		return
	}
	if req.Priority == "" {
		req.Priority = "none"
	}

	// SECURITY (defense-in-depth): when an author agent is supplied, verify it
	// actually belongs to the supplied crew+workspace. Without this, a
	// compromised agent could create an issue in another crew (cross-crew
	// override). The sidecar always forwards its trusted IPC agent identity.
	if req.AuthorAgentID != "" {
		var exists int
		err := h.db.QueryRowContext(r.Context(),
			`SELECT 1 FROM agents WHERE id = ? AND crew_id = ? AND workspace_id = ? AND deleted_at IS NULL`,
			req.AuthorAgentID, req.CrewID, req.WorkspaceID).Scan(&exists)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeProblem(w, r, http.StatusBadRequest, "author agent does not belong to the specified crew/workspace")
				return
			}
			internalError(w, r, h.logger, "validate author agent", err)
			return
		}
	}

	// A chat origin is resolved from durable run authority, never this field.
	if req.AuthorRunID != "" {
		req.AuthorChatID = ""
	}
	if h.checkChatIssueReplay(w, r, req.WorkspaceID, req.AuthorAgentID, req.AuthorRunID, req.OperationKey, "created", "", req) {
		return
	}
	// Names become ids only for the insert: req stays what the agent sent,
	// because its hash is what a retry under the same key is compared with.
	projectID, assigneeID := req.ProjectID, req.AssigneeID
	if projectID != nil && *projectID != "" {
		id, err := resolveIssueProjectRef(r.Context(), h.db, req.WorkspaceID, *projectID)
		if err != nil {
			h.writeIssueRefError(w, r, err)
			return
		}
		projectID = &id
	}
	if assigneeID != nil && *assigneeID != "" && (req.AssigneeType == nil || *req.AssigneeType != "user") {
		id, err := resolveIssueAssigneeRef(r.Context(), h.db, req.WorkspaceID, req.CrewID, *assigneeID)
		if err != nil {
			h.writeIssueRefError(w, r, err)
			return
		}
		assigneeID = &id
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		internalError(w, r, h.logger, "begin tx", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	op, replay, err := h.beginChatIssueOperation(r.Context(), tx, req.WorkspaceID, req.AuthorAgentID, req.AuthorRunID, req.OperationKey, "created", "", req)
	if err != nil {
		writeChatIssueError(w, err)
		return
	}
	if replay {
		_ = tx.Rollback()
		h.mutationDelivery().drainCommittedIssueMutation(req.WorkspaceID)
		writeChatIssueReplay(w, op.operation)
		return
	}
	if op != nil && op.actorType != "system" {
		var validAgent bool
		if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND workspace_id=? AND crew_id=? AND deleted_at IS NULL)`, req.AuthorAgentID, req.WorkspaceID, req.CrewID).Scan(&validAgent); err != nil {
			writeChatIssueError(w, err)
			return
		}
		if !validAgent {
			writeChatIssueError(w, runauthority.ErrIdentityMismatch)
			return
		}
	}
	authorChatID := req.AuthorChatID
	if op != nil {
		authorChatID = op.authority.ChatID
	}
	var parentID string
	if req.ParentIdentifier != "" {
		var perr error
		parentID, perr = authorizeIssueParent(r.Context(), tx, op, req.WorkspaceID, req.CrewID, req.ParentIdentifier)
		if perr != nil {
			var pe *issueParentError
			if errors.As(perr, &pe) {
				writeProblem(w, r, pe.status, pe.msg)
				return
			}
			internalError(w, r, h.logger, "authorize parent issue", perr)
			return
		}
	}

	// Creator attribution (v129): this endpoint is only reachable through
	// the sidecar's trusted IPC identity, so a supplied author_agent_id
	// (validated against crew+workspace above) is THE creator and the
	// channel is always the agent tool call. Chat/run provenance rides
	// along when the sidecar has it (v108 columns). All issue creation goes
	// through insertIssueTx — the single chokepoint shared with the
	// recurring-issue dispatcher.
	//
	// req.AssigneeID/req.AssigneeType are request-body-supplied and were NOT
	// validated against req.WorkspaceID anywhere on this path until this
	// endpoint was flagged as the 6th unguarded assignee_id write by
	// assignee_write_invariant_test.go — insertIssueTx now validates it (see
	// that function's comment); this handler only maps the resulting sentinel
	// errors below.
	id, identifier, err := insertIssueTx(r.Context(), tx, h.logger, issueSpec{
		WorkspaceID:   req.WorkspaceID,
		CrewID:        req.CrewID,
		Title:         req.Title,
		Description:   req.Description,
		Priority:      req.Priority,
		AssigneeType:  req.AssigneeType,
		AssigneeID:    assigneeID,
		Labels:        req.Labels,
		AuthoredVia:   "agent_tool_call",
		AuthorAgentID: req.AuthorAgentID,
		AuthorChatID:  authorChatID,
		AuthorRunID:   req.AuthorRunID,
		ProjectID:     projectID,
	})
	switch {
	case errors.Is(err, errIssueCrewNotFound):
		writeProblem(w, r, http.StatusNotFound, "Crew not found")
		return
	case errors.Is(err, errIssueNoLeadAgent):
		h.logger.Error("find lead agent", "crew_id", req.CrewID)
		writeProblem(w, r, http.StatusBadRequest, "Crew has no LEAD agent")
		return
	case errors.Is(err, errIssueAssigneeTypeInvalid), errors.Is(err, errIssueAssigneeNotInWorkspace):
		writeProblem(w, r, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		internalError(w, r, h.logger, "insert issue", err)
		return
	}
	if parentID != "" {
		if _, err := tx.ExecContext(r.Context(),
			`UPDATE missions SET parent_issue_id = ?, updated_at = ? WHERE id = ?`,
			parentID, time.Now().UTC().Format(time.RFC3339), id); err != nil {
			internalError(w, r, h.logger, "set parent issue", err)
			return
		}
	}
	// A later autonomous assignment of this issue must retain its requesting
	// human even when no public Start request supplies a fresh admission.
	originID, err := issueWorkOrigin(r.Context(), tx, op, req.WorkspaceID, req.AuthorRunID, req.AuthorAgentID)
	if err != nil {
		writeChatIssueError(w, err)
		return
	}
	if originID != "" {
		if _, err := tx.ExecContext(r.Context(), `UPDATE missions SET chat_origin_id=? WHERE id=?`, originID, id); err != nil {
			internalError(w, r, h.logger, "persist issue execution origin", err)
			return
		}
	}

	actorType, actorID := "agent", req.AuthorAgentID
	if actorID == "" {
		actorType, actorID = "system", "system"
	}
	if _, err := persistIssueActivityTx(r.Context(), tx, issueEvent{MissionID: id, ActorType: actorType, ActorID: actorID, RunID: req.AuthorRunID, Action: actionCreated, Details: req.Title}); err != nil {
		internalError(w, r, h.logger, "persist agent issue creation", err)
		return
	}
	if parentID != "" {
		if _, err := persistIssueActivityTx(r.Context(), tx, issueEvent{MissionID: id, ActorType: actorType, ActorID: actorID, RunID: req.AuthorRunID, Action: actionParentChanged, Details: req.ParentIdentifier}); err != nil {
			internalError(w, r, h.logger, "persist sub-issue parent", err)
			return
		}
	}
	result := map[string]string{"id": id, "identifier": identifier, "status": "BACKLOG"}
	if parentID != "" {
		result["parent_identifier"] = req.ParentIdentifier
	}
	if op != nil {
		result["operation_id"] = op.operation.ID
	}
	if err := completeChatIssueOperation(r.Context(), tx, op, id, result); err != nil {
		writeChatIssueError(w, err)
		return
	}
	if err := recordRoutineStepEffectTx(r.Context(), tx, http.StatusCreated, result); err != nil {
		writeRoutineStepEffectError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		internalError(w, r, h.logger, "commit issue", err)
		return
	}

	h.mutationDelivery().drainCommittedIssueMutation(req.WorkspaceID)
	if op != nil && op.authority.HumanAuthority != nil {
		broadcastChatEntityRefsInvalidation(r.Context(), h.hub, op.authority.ChatID)
	}
	broadcastIssueCardInvalidations(r.Context(), h.db, h.hub, req.WorkspaceID, id, false)
	if parentID != "" {
		// The parent's sub-issue list changed too; the link path refreshes
		// both cards, and so must the atomic create.
		broadcastIssueCardInvalidations(r.Context(), h.db, h.hub, req.WorkspaceID, parentID, false)
	}
	broadcastWorkspaceEvent(h.hub, req.WorkspaceID, "issue.created", map[string]string{"id": id, "identifier": identifier, "title": req.Title, "crew_id": req.CrewID})

	writeJSON(w, http.StatusCreated, result)
}

// writeIssueRefError answers a name that could not be resolved.
func (h *InternalIssueHandler) writeIssueRefError(w http.ResponseWriter, r *http.Request, err error) {
	var refErr *issueRefError
	if errors.As(err, &refErr) {
		writeProblem(w, r, http.StatusBadRequest, refErr.msg)
		return
	}
	internalError(w, r, h.logger, "resolve issue reference", err)
}

// UpdateStatus handles PATCH /api/v1/internal/issues/{identifier}
//
// Despite the name (kept so the route registration, the docs and the existing
// #1365 security suite stay pointing at the same symbol) this is the general
// agent-facing issue PATCH: status, priority, assignee, labels, estimate, due
// date, and an optional comment in the same call.
//
// Every field beyond status/priority names a row in ANOTHER table, and each one
// is fenced to the token's workspace the same way the public handler fences the
// session's:
//
//   - assignee_id → validateAssigneeWorkspace / resolveAssigneeType. A foreign
//     id is a 400, not a silent write: the read path resolves a display name
//     for whatever id is stored, so persisting a foreign one leaks that
//     tenant's user/agent name into this one.
//   - labels → the INSERT itself is workspace-scoped (SELECT … WHERE
//     workspace_id = ?), so a foreign label id simply attaches nothing.
//
// The fields this handler deliberately does NOT accept are the ones whose
// meaning is structural rather than editorial: title/description (rewriting the
// issue a human wrote is not a progress report), project_id, milestone_id,
// routine_id, sort_order, and parent_issue_id — the last one is reachable, but
// only through CreateRelation's sub_issue_of, where it is gated as a link
// rather than a free-form column write.
func (h *InternalIssueHandler) UpdateStatus(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("identifier")

	var req struct {
		WorkspaceID  string    `json:"workspace_id"`
		Status       string    `json:"status"`
		Priority     string    `json:"priority"`
		Comment      *string   `json:"comment"`
		AgentID      string    `json:"agent_id"`
		AssigneeType *string   `json:"assignee_type"`
		AssigneeID   *string   `json:"assignee_id"`
		DueDate      *string   `json:"due_date"`
		Estimate     *int      `json:"estimate"`
		Labels       *[]string `json:"labels"`
		// The routine run making this call. crewshipBody has always sent it;
		// this struct did not decode it, so it was dropped on the floor and
		// the resulting journal entry named no cause. That is what made the
		// composition depth cap unreachable — see
		// TestInternalIssue_UpdateStatus_StampsTheCausingRunOnTheJournalEntry.
		AuthorRunID  string `json:"author_run_id"`
		OperationKey string `json:"operation_key"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.WorkspaceID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace_id is required")
		return
	}
	// PR-F24 F-4: bound token may only update its own workspace's issues.
	if !assertInternalTokenWorkspace(w, r, req.WorkspaceID) {
		return
	}

	// Find the issue
	var missionID, crewID string
	var currentStatus string
	err := h.db.QueryRowContext(r.Context(),
		`SELECT id, crew_id FROM missions WHERE identifier = ? AND workspace_id = ?`,
		ident, req.WorkspaceID).Scan(&missionID, &crewID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusNotFound, "Issue not found")
			return
		}
		internalError(w, r, h.logger, "find issue for update", err)
		return
	}

	// #1365: a crew-bound (crwv1) token may only mutate its OWN crew's issues.
	// The workspace check above is necessary but not sufficient — a sibling
	// crew shares the tenant, and issue CREATE already enforces this boundary.
	// Fold the issue's own crew_id through the same helper the create path uses
	// so crwv1 tokens are held to their crew and wsv1 tokens keep workspace reach.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &crewID) {
		return
	}

	// Comments must carry a real author. mission_comments' CHECK only
	// allows ('user','agent'), so an empty agent_id can't be attributed —
	// pre-fix it was misfiled as an agent literally named "system".
	// Reject up front, before any mutation lands.
	if req.Comment != nil && *req.Comment != "" && req.AgentID == "" {
		writeProblem(w, r, http.StatusBadRequest, "agent_id is required when adding a comment")
		return
	}
	// …and it must be an agent of THIS workspace. The issue is already scoped
	// (F-4 below); the author was not, so an inline comment could be attributed
	// to a stranger and leak another tenant’s display name through the mention brief.
	if req.Comment != nil && *req.Comment != "" &&
		!h.assertAuthorAgentInWorkspace(w, r, req.WorkspaceID, req.AgentID) {
		return
	}

	// Actor identity for the audit trail. The sidecar forwards its trusted
	// IPC agent identity as agent_id; an empty value means a non-agent
	// internal caller, attributed to "system" (mission_activity's CHECK
	// allows it) rather than misfiled as an agent named "system".
	actorType := "agent"
	actorID := req.AgentID
	if actorID == "" {
		actorType = "system"
		actorID = "system"
	}

	if h.checkChatIssueReplay(w, r, req.WorkspaceID, req.AgentID, req.AuthorRunID, req.OperationKey, "updated", missionID, req) {
		return
	}
	ub := newUpdate()
	statusChanged := false

	if req.Priority != "" {
		ub.Set("priority", req.Priority)
	}

	// Assignee. An empty string is an explicit UNASSIGN (both columns go NULL
	// together — a dangling assignee_type with no id renders as "assigned to
	// nobody, of type agent" in every read path).
	assigneeChanged := false
	if req.AssigneeID != nil {
		if *req.AssigneeID == "" {
			ub.SetNull("assignee_id")
			ub.SetNull("assignee_type")
			// A10: an explicit unassign clears whichever typed slot was
			// occupied — the caller doesn't say which, and "assigned to
			// nobody" must not leave a stale owner or delegate behind.
			clearOwnerAndDelegate(ub)
			assigneeChanged = true
		} else {
			assigneeType, assigneeID := "", *req.AssigneeID
			if req.AssigneeType == nil || *req.AssigneeType == "agent" {
				id, err := resolveIssueAssigneeRef(r.Context(), h.db, req.WorkspaceID, crewID, assigneeID)
				if err != nil {
					h.writeIssueRefError(w, r, err)
					return
				}
				assigneeID = id
			}
			if req.AssigneeType != nil {
				assigneeType = *req.AssigneeType
				if assigneeType != "user" && assigneeType != "agent" {
					writeProblem(w, r, http.StatusBadRequest,
						"assignee_type must be 'user' or 'agent' when assignee_id is set")
					return
				}
				ok, vErr := validateAssigneeWorkspace(r.Context(), h.db, assigneeType, assigneeID, req.WorkspaceID)
				if vErr != nil {
					internalError(w, r, h.logger, "validate assignee_id", vErr)
					return
				}
				if !ok {
					writeProblem(w, r, http.StatusBadRequest, "assignee_id does not exist in this workspace")
					return
				}
			} else {
				// Type omitted: resolve it rather than inheriting the row's
				// stale value. Trusting the stale type false-rejects a
				// legitimate user→agent reassignment (the public handler's
				// bug; do not reintroduce it here).
				var ok bool
				var rErr error
				assigneeType, ok, rErr = resolveAssigneeType(r.Context(), h.db, assigneeID, req.WorkspaceID)
				if rErr != nil {
					internalError(w, r, h.logger, "resolve assignee_type", rErr)
					return
				}
				if !ok {
					writeProblem(w, r, http.StatusBadRequest, "assignee_id does not exist in this workspace")
					return
				}
			}
			ub.Set("assignee_type", assigneeType)
			ub.Set("assignee_id", assigneeID)
			// A10 (I5): route the write to the typed owner or delegate
			// column alongside the legacy pair above.
			setOwnerOrDelegate(ub, assigneeType, assigneeID)
			assigneeChanged = true
		}
	}
	if req.DueDate != nil {
		if *req.DueDate == "" {
			ub.SetNull("due_date")
		} else {
			// due_date is a TEXT column, so an unvalidated write persists
			// whatever the model produced. A human picking a date in the UI
			// cannot send "tomorrow", "next sprint" or "2026-13-45"; an agent
			// writing JSON by hand can, and every reader downstream
			// (parseISODateAsLocal in the issue panel, the overdue filters)
			// then gets an Invalid Date it renders as garbage. Parse it here,
			// where the value enters, rather than defending in each reader.
			if !validIssueDueDate(*req.DueDate) {
				writeProblem(w, r, http.StatusBadRequest,
					"due_date must be YYYY-MM-DD or an RFC 3339 timestamp")
				return
			}
			ub.Set("due_date", *req.DueDate)
		}
	}
	if req.Estimate != nil {
		ub.Set("estimate", *req.Estimate)
	}

	hasComment := req.Comment != nil && *req.Comment != ""
	// Set inside the transaction, read after it commits, by the @mention
	// trigger. Empty means no inline comment was written, so nothing to parse.
	var inlineCommentID string
	operationResult := map[string]any{"status": "ok"}
	effectiveStatus := req.Status
	var stopped []cancelTarget

	var evs []issueEvent
	ev := func(action issueAction, details string) {
		evs = append(evs, issueEvent{
			MissionID: missionID, ActorType: actorType, ActorID: actorID,
			RunID:  req.AuthorRunID,
			Action: action, Details: details,
		})
	}

	// The column update, the label replacement and the comment go in ONE
	// transaction, the same shape Create already uses. Label replacement is
	// DELETE-then-INSERT: run outside a transaction, a failure between the two
	// leaves the issue stripped of the labels it had and carrying only some of
	// the requested ones, while the handler still answers 200 — a partial write
	// the caller records as a success.
	//
	// The comment is in here for the same reason and one more. It used to be a
	// bare Exec whose error was logged under that same 200 — the twin of the
	// label bug, ten lines below it — and this PR makes the comment the agent's
	// primary way of reporting progress to a human. "Moved to IN_PROGRESS" with
	// the explanation silently dropped is worse than the whole call failing.
	// A routine step's write always takes the transaction: its step-effect
	// row must commit with it (#5332).
	if req.Status != "" || !ub.Empty() || req.Labels != nil || hasComment || req.AuthorRunID != "" || routineStepEffectFrom(r.Context()) != nil {
		tx, err := h.db.BeginTx(r.Context(), nil)
		if err != nil {
			internalError(w, r, h.logger, "begin issue update tx", err)
			return
		}
		defer tx.Rollback() //nolint:errcheck
		op, replay, err := h.beginChatIssueOperation(r.Context(), tx, req.WorkspaceID, req.AgentID, req.AuthorRunID, req.OperationKey, "updated", missionID, req)
		if err != nil {
			writeChatIssueError(w, err)
			return
		}
		if replay {
			_ = tx.Rollback()
			h.mutationDelivery().drainCommittedIssueMutation(req.WorkspaceID)
			writeChatIssueReplay(w, op.operation)
			return
		}
		if req.Status != "" || req.AssigneeID != nil {
			var mode string
			var reviewRequired bool
			if err := tx.QueryRowContext(r.Context(), `
				SELECT m.status, COALESCE(w.mode, ''), COALESCE(w.client_review_required, 1)
				FROM missions m LEFT JOIN issue_work w ON w.mission_id=m.id
				WHERE m.id=?`, missionID).Scan(&currentStatus, &mode, &reviewRequired); err != nil {
				internalError(w, r, h.logger, "issue work guard", err)
				return
			}
			if mode == "human" {
				writeProblem(w, r, 409, "This issue is held by a human. Post findings as a comment; the human decides when to hand it back.")
				return
			}
			if req.Status == "DONE" && reviewRequired && currentStatus != "DONE" {
				effectiveStatus = "REVIEW"
				operationResult["status"] = effectiveStatus
				operationResult["acceptance_required"] = true
			}
		}
		if effectiveStatus != "" && effectiveStatus != currentStatus {
			if !slices.Contains(validIssueTransitions[currentStatus], effectiveStatus) {
				writeProblem(w, r, http.StatusBadRequest, issueTransitionRefusal(currentStatus, effectiveStatus))
				return
			}
			ub.Set("status", effectiveStatus)
			statusChanged = true
			switch effectiveStatus {
			case "DONE", "CANCELLED", "DUPLICATE":
				ub.Set("completed_at", time.Now().UTC().Format(time.RFC3339))
			}
			evs = append(evs, issueEvent{
				MissionID: missionID, ActorType: actorType, ActorID: actorID, RunID: req.AuthorRunID,
				Action: actionStatusChanged, Details: currentStatus + " → " + effectiveStatus,
				From: currentStatus, To: effectiveStatus,
			})
		}
		if req.Priority != "" {
			ev(actionPriorityChanged, req.Priority)
		}
		if assigneeChanged {
			ev(actionAssigneeChanged, "assignee_id: "+*req.AssigneeID)
		}

		if !ub.Empty() {
			query, args := ub.Build("missions", "id = ?", missionID)
			if _, err := tx.ExecContext(r.Context(), query, args...); err != nil {
				internalError(w, r, h.logger, "update issue", err)
				return
			}
			if statusChanged && endsIssueWork(effectiveStatus) {
				if stopped, err = stopIssueWorkTx(r.Context(), tx, missionID, issueWorkCaller{agentID: req.AgentID, runID: req.AuthorRunID}, time.Now().UTC().Format(time.RFC3339)); err != nil {
					internalError(w, r, h.logger, "stop the work of a cancelled issue", err)
					return
				}
			}
			// After the write, so a new assignee counts; a refusal rolls back.
			// A routine step keeps its own meaning of the status.
			if statusChanged && effectiveStatus == "IN_PROGRESS" && req.AgentID != "" && hostPipelineRunID(r.Context()) == "" {
				if err := refuseIdleHandover(r.Context(), tx, missionID, ident, req.AgentID); err != nil {
					writeIssueStartError(w, r, h.logger, err)
					return
				}
			}
		}

		// Comment goes in before the labels, not after. Ordering inside a
		// transaction is normally irrelevant — but the comment is the row that
		// describes WHY the other changes happened, so if a later statement
		// fails it must be the rollback that removes it, not the fact that it
		// was never reached. Writing it last makes "no comment on failure" true
		// by accident, which is unprovable and stops being true the moment
		// another statement is appended below it.
		//
		// agent_id presence was validated above, so the author is always a real
		// agent here.
		if hasComment {
			now := time.Now().UTC().Format(time.RFC3339)
			// The id is hoisted out of the transaction because the @mention
			// trigger runs AFTER the commit and needs to name the row it is
			// recording mentions for. A PATCH's inline comment is a third
			// comment door (#1768 item 3) — it carries agent-authored prose
			// exactly like CreateComment does, so it must parse too.
			inlineCommentID = generateCUID()
			originID, err := issueWorkOrigin(r.Context(), tx, op, req.WorkspaceID, req.AuthorRunID, req.AgentID)
			if err != nil {
				writeChatIssueError(w, err)
				return
			}
			if _, err := tx.ExecContext(r.Context(), `
				INSERT INTO mission_comments (id, mission_id, author_type, author_id, body, created_at, updated_at, chat_origin_id)
				VALUES (?, ?, 'agent', ?, ?, ?, ?, NULLIF(?,''))`,
				inlineCommentID, missionID, req.AgentID, *req.Comment, now, now, originID); err != nil {
				internalError(w, r, h.logger, "insert internal comment", err)
				return
			}
			if err := runauthority.KeepIssueQuestion(r.Context(), tx, missionID, req.WorkspaceID, originID); err != nil {
				internalError(w, r, h.logger, "keep issue origin", err)
				return
			}
		}

		// Labels are a full REPLACEMENT (matching the public handler), so an
		// empty array clears them. The insert is workspace-scoped by
		// construction: mission_labels carries no workspace column, so a label
		// id from another tenant would otherwise attach and the read path's
		// join would render that tenant's label name and colour inside this
		// one. A foreign / unknown id therefore matches no row and attaches
		// nothing — that silence is the intended behaviour, and distinct from
		// a driver or constraint error, which now fails the whole request
		// instead of being logged under a 200.
		if req.Labels != nil {
			valid := make([]string, 0, len(*req.Labels))
			for _, label := range *req.Labels {
				var exists bool
				if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM labels WHERE id=? AND workspace_id=?)`, label, req.WorkspaceID).Scan(&exists); err != nil {
					internalError(w, r, h.logger, "validate agent issue labels", err)
					return
				}
				if exists {
					valid = append(valid, label)
				}
			}
			if err := replaceIssueLabelsTx(r.Context(), tx, missionID, valid); err != nil {
				internalError(w, r, h.logger, "replace agent issue labels", err)
				return
			}
		}

		for _, ev := range evs {
			if _, err := persistIssueActivityTx(r.Context(), tx, ev); err != nil {
				internalError(w, r, h.logger, "persist agent issue activity", err)
				return
			}
		}
		if inlineCommentID != "" {
			if _, err := persistIssueActivityTx(r.Context(), tx, issueEvent{MissionID: missionID, ActorType: "agent", ActorID: req.AgentID, RunID: req.AuthorRunID, Action: actionCommented, Details: "Comment added"}); err != nil {
				internalError(w, r, h.logger, "persist inline comment audit", err)
				return
			}
			if err := persistIssueCommentMentionsTx(r.Context(), tx, req.WorkspaceID, missionID, ident, inlineCommentID, *req.Comment, "agent", req.AgentID, req.AuthorRunID); err != nil {
				internalError(w, r, h.logger, "persist agent inline mentions", err)
				return
			}
		}
		result := operationResult
		if op != nil {
			result["operation_id"] = op.operation.ID
		}
		if err := completeChatIssueOperation(r.Context(), tx, op, missionID, result); err != nil {
			writeChatIssueError(w, err)
			return
		}
		if err := recordRoutineStepEffectTx(r.Context(), tx, http.StatusOK, operationResult); err != nil {
			writeRoutineStepEffectError(w, err)
			return
		}
		if err := tx.Commit(); err != nil {
			internalError(w, r, h.logger, "commit issue update", err)
			return
		}
		if op != nil && op.authority.HumanAuthority != nil {
			broadcastChatEntityRefsInvalidation(r.Context(), h.hub, op.authority.ChatID)
		}
		broadcastIssueCardInvalidations(r.Context(), h.db, h.hub, req.WorkspaceID, missionID, false)
	}

	delivery := h.mutationDelivery()
	delivery.drainCommittedIssueMutation(req.WorkspaceID)
	delivery.hardStopTargets(r.Context(), req.WorkspaceID, ident, stopped)
	broadcastWorkspaceEvent(h.hub, req.WorkspaceID, "issue.updated", map[string]string{"id": missionID, "identifier": ident})

	// Mirrors the human PATCH's issue.status_changed broadcast (#2257,
	// issue_handler_update.go) — same reasoning: issue.updated above is a
	// refetch hint, this carries crew_id/from/to so a board can move the
	// card without one.
	if statusChanged {
		broadcastWorkspaceEvent(h.hub, req.WorkspaceID, "issue.status_changed", map[string]string{
			"id": missionID, "identifier": ident, "crew_id": crewID,
			"status": effectiveStatus, "from": currentStatus, "to": effectiveStatus,
		})
	}

	writeJSON(w, http.StatusOK, operationResult)
}

// CreateComment handles POST /api/v1/internal/issues/{identifier}/comments
// Allows agents to comment on issues.
func (h *InternalIssueHandler) CreateComment(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("identifier")

	var req struct {
		WorkspaceID  string `json:"workspace_id"`
		AgentID      string `json:"agent_id"`
		Body         string `json:"body"`
		AuthorRunID  string `json:"author_run_id"`
		OperationKey string `json:"operation_key"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.Body == "" || req.WorkspaceID == "" {
		writeProblem(w, r, http.StatusBadRequest, "body and workspace_id are required")
		return
	}
	// Comments must carry a real author: mission_comments' CHECK only
	// allows ('user','agent'). Pre-fix, an empty agent_id was misfiled as
	// an agent literally named "system" — reject instead.
	if req.AgentID == "" {
		writeProblem(w, r, http.StatusBadRequest, "agent_id is required")
		return
	}
	// PR-F24 F-4: bound token may only comment on its own workspace's issues.
	if !assertInternalTokenWorkspace(w, r, req.WorkspaceID) {
		return
	}
	// The AUTHOR needs the same binding the issue has. Without it the id is
	// accepted on nothing but being non-empty.
	if !h.assertAuthorAgentInWorkspace(w, r, req.WorkspaceID, req.AgentID) {
		return
	}

	var missionID, crewID, issueTitle string
	err := h.db.QueryRowContext(r.Context(),
		`SELECT id, crew_id, title FROM missions WHERE identifier = ? AND workspace_id = ?`,
		ident, req.WorkspaceID).Scan(&missionID, &crewID, &issueTitle)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusNotFound, "Issue not found")
			return
		}
		internalError(w, r, h.logger, "find issue for comment", err)
		return
	}
	// #1365: a crew-bound (crwv1) token may only comment on its OWN crew's
	// issues — mirror the guard on UpdateStatus and the issue CREATE path.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &crewID) {
		return
	}

	if h.checkChatIssueReplay(w, r, req.WorkspaceID, req.AgentID, req.AuthorRunID, req.OperationKey, "commented", missionID, req) {
		return
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		internalError(w, r, h.logger, "begin issue comment", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	op, replay, err := h.beginChatIssueOperation(r.Context(), tx, req.WorkspaceID, req.AgentID, req.AuthorRunID, req.OperationKey, "commented", missionID, req)
	if err != nil {
		writeChatIssueError(w, err)
		return
	}
	if replay {
		_ = tx.Rollback()
		h.mutationDelivery().drainCommittedIssueMutation(req.WorkspaceID)
		writeChatIssueReplay(w, op.operation)
		return
	}
	commentID := generateCUID()
	now := time.Now().UTC().Format(time.RFC3339)
	// agent_id presence was validated above — the author is always a real agent.
	authorType := "agent"
	authorID := req.AgentID
	originID, err := issueWorkOrigin(r.Context(), tx, op, req.WorkspaceID, req.AuthorRunID, req.AgentID)
	if err != nil {
		writeChatIssueError(w, err)
		return
	}

	_, err = tx.ExecContext(r.Context(), `
		INSERT INTO mission_comments (id, mission_id, author_type, author_id, body, created_at, updated_at, chat_origin_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?,''))`,
		commentID, missionID, authorType, authorID, req.Body, now, now, originID)
	if err != nil {
		internalError(w, r, h.logger, "insert comment", err)
		return
	}
	if err := runauthority.KeepIssueQuestion(r.Context(), tx, missionID, req.WorkspaceID, originID); err != nil {
		internalError(w, r, h.logger, "keep issue origin", err)
		return
	}

	if _, err := persistIssueActivityTx(r.Context(), tx, issueEvent{MissionID: missionID, ActorType: authorType, ActorID: authorID, RunID: req.AuthorRunID, Action: actionCommented, Details: "Comment added"}); err != nil {
		internalError(w, r, h.logger, "persist agent comment activity", err)
		return
	}
	if err := persistIssueCommentMentionsTx(r.Context(), tx, req.WorkspaceID, missionID, ident, commentID, req.Body, authorType, authorID, req.AuthorRunID); err != nil {
		internalError(w, r, h.logger, "persist agent comment mentions", err)
		return
	}
	result := commentResponse{ID: commentID, MissionID: missionID, AuthorType: authorType, AuthorID: authorID, Body: req.Body, CreatedAt: now, UpdatedAt: now}
	if op != nil {
		result.OperationID = op.operation.ID
	}
	if err := completeChatIssueOperation(r.Context(), tx, op, missionID, result); err != nil {
		writeChatIssueError(w, err)
		return
	}
	if err := recordRoutineStepEffectTx(r.Context(), tx, http.StatusCreated, result); err != nil {
		writeRoutineStepEffectError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		internalError(w, r, h.logger, "commit issue comment", err)
		return
	}

	h.mutationDelivery().drainCommittedIssueMutation(req.WorkspaceID)

	if op != nil && op.authority.HumanAuthority != nil {
		broadcastChatEntityRefsInvalidation(r.Context(), h.hub, op.authority.ChatID)
	}
	broadcastIssueCardInvalidations(r.Context(), h.db, h.hub, req.WorkspaceID, missionID, false)
	broadcastWorkspaceEvent(h.hub, req.WorkspaceID, "issue.updated", map[string]string{"id": missionID, "identifier": ident})

	writeJSON(w, http.StatusCreated, result)
}

// ListComments handles GET /api/v1/internal/issues/{identifier}/comments —
// the sidecar comment-READ verb §11.1 names (work package B5, #2345):
// "today the sidecar can write a comment but cannot read the thread ...
// which is why an agent that wants history has no option but to be handed
// all of it." Mirrors Get's own scoping exactly (workspace_id query param,
// no crew filter on this single-issue-by-identifier read — the same
// precedent Get itself sets), and CreateComment's row shape (mission_comments
// joined to the author's display name).
func (h *InternalIssueHandler) ListComments(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("identifier")
	wsID := r.URL.Query().Get("workspace_id")
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace_id is required")
		return
	}

	scope, scopeArgs := issueReadScope(r)
	var missionID string
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT m.id FROM missions m WHERE m.identifier = ? AND m.workspace_id = ? AND `+scope,
		append([]any{ident, wsID}, scopeArgs...)...).Scan(&missionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusNotFound, "Issue not found")
			return
		}
		internalError(w, r, h.logger, "internal list comments: resolve issue", err)
		return
	}

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT mc.id, mc.mission_id, mc.author_type, mc.author_id,
		       COALESCE(CASE
		         WHEN mc.author_type = 'user' THEN (SELECT full_name FROM users WHERE id = mc.author_id)
		         WHEN mc.author_type = 'agent' THEN (SELECT name FROM agents WHERE id = mc.author_id)
		         ELSE ''
		       END, ''),
		       mc.body, mc.created_at, mc.updated_at
		FROM mission_comments mc
		WHERE mc.mission_id = ?
		ORDER BY mc.created_at ASC`, missionID)
	if err != nil {
		internalError(w, r, h.logger, "internal list comments: query", err)
		return
	}
	defer rows.Close()

	result := []commentResponse{}
	for rows.Next() {
		var c commentResponse
		if err := rows.Scan(&c.ID, &c.MissionID, &c.AuthorType, &c.AuthorID,
			&c.AuthorName, &c.Body, &c.CreatedAt, &c.UpdatedAt); err != nil {
			internalError(w, r, h.logger, "internal list comments: scan", err)
			return
		}
		c.Body = setupfail.AgentWorkText(c.AuthorType, c.Body)
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		internalError(w, r, h.logger, "internal list comments: rows", err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
