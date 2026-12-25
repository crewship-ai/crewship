package api

// Pages — the grants surface (docs/specs/pages.md §7.1 rule 3, §7.1b, §11).
//
//	GET    /api/v1/pages/{slug}/grants
//	PUT    /api/v1/pages/{slug}/grants
//	DELETE /api/v1/pages/{slug}/grants
//
// Until this file existed, page_grants was honoured on read and writable only
// by hand in SQL — which made the whole multi-agent permission model of §7.1b
// unreachable from the product. This is the "who may look at this page"
// control, and the three verbs of §7.1b (read / produce / write) are issued
// and withdrawn here or nowhere.
//
// Four properties, each of which is a rule that fails quietly when it is
// wrong:
//
//  1. ONLY A HUMAN ISSUES A GRANT (§7.1b rule 1). The refusal is the first
//     thing every mutation does, before the body is read, and it is a positive
//     test for a human credential rather than a blocklist of agent markers —
//     see pageGrantCallerIsAgent. `granted_by_user_id` is NOT NULL by
//     migration, so the schema refuses an agent-issued row even if this check
//     were ever removed; the handler refusing FIRST is what makes the refusal
//     legible instead of a constraint violation.
//
//  2. ISSUING IS NOT DELEGABLE. The gate is ownership of the page or
//     ADMIN/OWNER of the workspace (§7.1 rule 3) and it deliberately does NOT
//     consult page_grants: a `write` grantee may rearrange the page, not widen
//     who reaches it. Otherwise the first grant issued is the last one anybody
//     controls. One level is narrower still: Edit (`write`) to an AGENT is
//     delegated by the page's owner only (R71 §0.14/1, mayDelegateAgentEdit);
//     a workspace role does not imply it.
//
//  3. REVOKE IS SYMMETRIC WITH GRANT (§11b decision 13). Every subject kind
//     that can be granted can be revoked by the same reference, and a revoke
//     with no --level removes every level that subject holds. An asymmetric
//     revoke is how a grant becomes impossible to remove.
//
//  4. EVERY CHANGE IS JOURNALLED, actor and subject recorded (§7.1b) — an ACL
//     nobody can audit is not a security control. One entry per operation for replacement, otherwise per row,
//     so a revoke that removed three levels reads as three facts rather than
//     one summary a reviewer has to interpret.
//
// What this file does NOT do: it never widens what a grantee may SEE of a
// crew's data. §7.1 rule 3 is enforced where visibility is decided
// (canSeePanel, which does not read grants at all), and a grant issued here
// reaches the PAGE only.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
)

// ── The wire ───────────────────────────────────────────────────────────────

// pageGrantWire is one grant as the API sends it.
//
// Subject is the REFERENCE a person types (an email, a crew slug, an agent
// slug) and SubjectID is the stored id. Both travel: the id is what the
// permission checks compare, the reference is what the CLI prints and what a
// human recognises in an audit.
//
// Live and InertReason are the use-time verdict from §7.1b — whether the human
// who issued this grant could still issue it today. A row whose issuer has
// lost their standing is NOT hidden from this listing: it is shown, inert,
// with the reason, because "the grant you added is doing nothing" is precisely
// what the page owner needs to be told.
type pageGrantWire struct {
	SubjectType     string   `json:"subject_type"`
	Subject         string   `json:"subject"`
	SubjectID       string   `json:"subject_id"`
	Level           string   `json:"level"`
	Panels          []string `json:"panels,omitempty"`
	GrantedBy       string   `json:"granted_by"`
	GrantedByUserID string   `json:"granted_by_user_id"`
	GrantedAt       string   `json:"granted_at"`
	Live            bool     `json:"live"`
	InertReason     string   `json:"inert_reason,omitempty"`
}

// pageGrantsWire is the envelope all three verbs answer with: the page, and
// its complete grant list AFTER the change. A mutation that returned only what
// it changed would leave the CLI guessing at the resulting state, and the
// resulting state is the only thing an operator is deciding about.
type pageGrantsWire struct {
	ConditionalWrites bool                `json:"conditional_writes,omitempty"`
	RecipientLevels   map[string][]string `json:"recipient_levels,omitempty"`
	Page              string              `json:"page"`
	Grants            []pageGrantWire     `json:"grants"`
	Changed           int                 `json:"changed,omitempty"`
	// CanDelegateAgentEdit is whether the CALLER may grant an agent write
	// (R71 §0.14/1: the page owner only), so a client hides the choice from
	// everyone the server would refuse rather than offering it.
	CanDelegateAgentEdit bool `json:"can_delegate_agent_edit"`
	// CreatorAgent is told to the owner only (craftCreatorAgent).
	CreatorAgent *pageCreatorAgent `json:"creator_agent,omitempty"`
}

// pageCreatorAgent is the agent that made the owner's Craft document in a
// private chat with them. It may change the document there without any grant
// while EditsOn, so removing its grant alone does not stop it.
type pageCreatorAgent struct {
	AgentID string `json:"agent_id"`
	ChatID  string `json:"chat_id"`
	EditsOn bool   `json:"edits_on"`
}

// pageGrantWriteRequest is the PUT body.
//
// `subject` is a reference, not an id, in the same way `owner: crew/lookout`
// is in a page spec: the ids are CUIDs nobody types. `panels` is meaningful
// for produce alone — the database says so with a CHECK, and the handler says
// so with a 400 rather than storing a scope that would read to a reviewer as a
// scope while the code ignored it.
type pageGrantWriteRequest struct {
	ExpectedLevels json.RawMessage `json:"expected_levels,omitempty"`
	ReplaceLevels  json.RawMessage `json:"replace_levels,omitempty"`
	SubjectType    string          `json:"subject_type"`
	Subject        string          `json:"subject"`
	SubjectID      string          `json:"subject_id"`
	Level          string          `json:"level"`
	Panels         []string        `json:"panels"`
}

// ── 1. List — GET /api/v1/pages/{slug}/grants ──────────────────────────────

// ListGrants returns the page's complete ACL, including the rows that are
// currently inert.
func (h *PageHandler) ListGrants(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	r, read, ready := h.beginPageMetadataRead(w, r)
	if !ready {
		return
	}
	defer read.tx.Rollback()

	wsID := WorkspaceIDFromContext(r.Context())
	rec, ok := h.grantPage(w, r, wsID)
	if !ok {
		return
	}
	// Reading an ACL is not reading a page: it names people, their crews and
	// the agents somebody trusted, so it is the owner's and the admin's, not
	// every workspace member's.
	if !h.mayAdministerGrants(r.Context(), wsID, user.ID, RoleFromContext(r.Context()), rec) {
		h.refusePageAction(w, r, rec, pageGrantAdminRefusal, "")
		return
	}
	out, ok := h.grantsDocument(w, r, wsID, rec, 0)
	if !ok {
		return
	}
	out.ConditionalWrites = true
	if r.URL.Query().Get("recipient_options") == "1" {
		levels, err := h.recipientOptions(r.Context(), read.tx, wsID, rec, r.URL.Query().Get("recipient_id"))
		if err != nil {
			replyInternalError(w, h.logger, "load sharing choices", err)
			return
		}
		out.RecipientLevels = levels
	}
	if !h.finishMetadataRead(w, r, read) {
		return
	}

	writeJSON(w, http.StatusOK, out)
}

// ── 2. Grant — PUT /api/v1/pages/{slug}/grants ─────────────────────────────

// PutGrant issues (or re-issues) one grant. PUT rather than POST because the
// row is identified by (page, subject_type, subject, level) and re-running the
// same command must be the same state, not a second row.
//
// Re-issuing re-anchors `granted_by_user_id` to the human running it. That is
// deliberate and it is the §7.1b invariant working as intended: the authority
// behind a grant is whoever vouches for it NOW, so the person re-issuing takes
// it over from whoever issued it before. It is also the only way back for a
// retired grant (#5069): a new operation, journalled like any other.
func (h *PageHandler) PutGrant(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	// §7.1b rule 1, before anything else is read.
	if isAgent, reason := pageGrantCallerIsAgent(r); isAgent {
		replyError(w, http.StatusForbidden, reason)
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	rec, ok := h.grantPage(w, r, wsID)
	if !ok {
		return
	}
	if !h.mayAdministerGrants(r.Context(), wsID, user.ID, RoleFromContext(r.Context()), rec) {
		h.refusePageAction(w, r, rec, pageGrantAdminRefusal, "")
		return
	}

	body, ok := readCapped(w, r, pages.MaxSpecBytes, "grant request")
	if !ok {
		return
	}
	var req pageGrantWriteRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.SubjectID = strings.TrimSpace(req.SubjectID)
	req.Subject = strings.TrimSpace(req.Subject)
	if req.SubjectID != "" {
		if req.Subject != "" && req.Subject != req.SubjectID {
			replyError(w, http.StatusBadRequest, "subject and subject_id conflict")
			return
		}
		req.Subject = req.SubjectID
	}
	req.SubjectType = strings.ToLower(strings.TrimSpace(req.SubjectType))
	req.Level = strings.ToLower(strings.TrimSpace(req.Level))
	req.Subject = strings.TrimSpace(req.Subject)

	if !validPageSubjectType(req.SubjectType) {
		replyError(w, http.StatusBadRequest,
			`subject_type must be "user", "crew", "agent" or "workspace" (§7.1b: an agent is named, never implied; "workspace" is everyone here)`)
		return
	}
	if req.Subject == "" && req.SubjectType != pageSubjectWorkspace {
		replyError(w, http.StatusBadRequest, "subject is required: the user, crew or agent the grant is for")
		return
	}
	if !validPageGrantLevel(req.Level) {
		replyError(w, http.StatusBadRequest,
			`level must be "read", "comment", "propose", "produce" or "write"`)
		return
	}
	if req.Level == pageGrantComment && req.SubjectType == pageSubjectAgent {
		replyError(w, http.StatusBadRequest, "comment grants name people, never agents")
		return
	}
	if req.Level == pageGrantPropose && req.SubjectType != pageSubjectAgent {
		replyError(w, http.StatusBadRequest, "propose grants name agents; people comment or edit")
		return
	}
	// The workspace subject reads or writes, never produces (#2533 §3/14):
	// produce names a producer, and "everyone in the workspace" is not one.
	if req.SubjectType == pageSubjectWorkspace && !workspaceSubjectLevelAllowed(req.Level) {
		replyError(w, http.StatusBadRequest,
			`a grant to everyone in the workspace carries "read", "comment" or "write", never "produce": a producer is one named subject, and everyone is not one`)
		return
	}
	if !h.privateAgentShare(w, r, rec, user, req.SubjectType, req.Level) {
		return
	}
	// A workbook editor is named only by its owner through `workbook share`,
	// which checks the editor and keeps the owner as issuer. A generic write
	// grant would be a second path to editor, or would silently re-anchor an
	// existing editor's grant to another issuer and disable it.
	if rec.HasWorkbook && req.Level == pageGrantWrite {
		replyError(w, http.StatusConflict, "workbook editors are named by the owner with `crewship workbook share`; generic write grants are refused on a workbook page")
		return
	}
	panels := trimPageGrantPanels(req.Panels)
	if len(panels) > 0 && req.Level != pageGrantProduce {
		replyError(w, http.StatusBadRequest, fmt.Sprintf(
			"--panels scopes a produce grant and nothing else; %q covers the whole page, "+
				"and storing a panel list against it would read as a scope the code ignores", req.Level))
		return
	}
	tx, r, rec, ok := h.beginPageGrantMutation(w, r, wsID)
	if !ok {
		return
	}
	defer tx.Rollback()
	if !h.privateAgentShare(w, r, rec, user, req.SubjectType, req.Level) {
		return
	}

	// R71 §0.14/1: Edit is delegated to an agent by the page's OWNER only,
	// Edit of the spec (write) and of the data (produce) alike. Asked inside
	// the mutation transaction, against the page as it stands there. A
	// workspace ADMIN/OWNER role still issues agent read and every human
	// grant (mayAdministerGrants above), and may still revoke.
	// A crew produce grant delegates data Edit to every agent and routine of
	// that crew (crewMayProduce), so it is owner-only too (#5260).
	if pageGrantDelegatesToAgents(req.SubjectType, req.Level) && !h.mayDelegateAgentEdit(r.Context(), wsID, user.ID, rec) {
		replyError(w, http.StatusForbidden, pageAgentEditOwnerOnlyRefusal)
		return
	}

	// A scope naming a panel this page does not have is a grant that silently
	// covers nothing. Refuse it here rather than let somebody believe an agent
	// was authorised.
	if len(panels) > 0 {
		known, err := h.pagePanelIDs(r.Context(), wsID, rec)
		if err != nil {
			replyInternalError(w, h.logger, "load page panels for grant", err)
			return
		}
		for _, id := range panels {
			if !known[id] {
				replyError(w, http.StatusBadRequest, fmt.Sprintf(
					"page %q has no panel %q; a produce grant scoped to a panel that does not exist authorises nothing",
					rec.Slug, id))
				return
			}
		}
	}

	subjectID, subjectRef, ok := h.resolveGrantSubject(w, r, wsID, req.SubjectType, req.Subject)
	if !ok {
		return
	}
	if rec.PrivateAudience {
		var live bool
		if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND workspace_id=? AND deleted_at IS NULL AND expired_at IS NULL)`, subjectID, wsID).Scan(&live); err != nil {
			replyInternalError(w, h.logger, "check agent for private document", err)
			return
		}
		if !live {
			replyError(w, http.StatusBadRequest, "this agent is no longer available")
			return
		}
	}
	if req.SubjectType == pageSubjectUser {
		allowed, err := h.recipientCanReceive(r.Context(), tx, wsID, rec, subjectID, req.Level)
		if err != nil {
			replyInternalError(w, h.logger, "check grant level", err)
			return
		}
		if !allowed {
			replyError(w, http.StatusConflict, "This person cannot use that access level.")
			return
		}
	}

	var panelJSON any
	if len(panels) > 0 {
		encoded, err := json.Marshal(panels)
		if err != nil {
			replyInternalError(w, h.logger, "marshal grant panel scope", err)
			return
		}
		panelJSON = string(encoded)
	}
	now, err := pageGrantIssuedAt(r.Context(), tx, h.evaluator().Now(), rec.ID, req.SubjectType, subjectID, req.Level, user.ID)
	if err != nil {
		replyInternalError(w, h.logger, "stamp page grant", err)
		return
	}

	before, err := readPageGrantSubject(r.Context(), tx, rec.ID, "", "")
	if err != nil {
		replyInternalError(w, h.logger, "read previous page grant", err)
		return
	}
	var replaced []pageGrantSnapshot
	if req.ReplaceLevels != nil || req.ExpectedLevels != nil {
		replace := req.ReplaceLevels != nil
		raw := req.ExpectedLevels
		if replace {
			if raw != nil {
				replyError(w, 400, "choose either expected_levels or replace_levels")
				return
			}
			raw = req.ReplaceLevels
		}
		var want []string
		if json.Unmarshal(raw, &want) != nil || want == nil || (replace && len(want) == 0) || len(want) > 3 || req.Level == pageGrantProduce {
			replyError(w, 400, "expected direct levels must be an array and the target cannot be produce")
			return
		}
		slices.Sort(want)
		for i, level := range want {
			if !validPageGrantLevel(level) || level == pageGrantProduce || (level == pageGrantPropose && req.SubjectType != pageSubjectAgent) || (level == pageGrantComment && req.SubjectType == pageSubjectAgent) || (i > 0 && want[i-1] == level) {
				replyError(w, 400, "invalid or duplicate replacement level")
				return
			}
		}
		// readPageGrantSubject orders by level within a subject.
		var held []string
		for _, g := range before {
			if g.SubjectType == req.SubjectType && g.SubjectID == subjectID && g.Level != pageGrantProduce {
				held = append(held, g.Level)
				if replace {
					replaced = append(replaced, g)
				}
			}
		}
		if replace && len(held) == 1 && held[0] == req.Level {
			out, ok := h.grantsDocument(w, r, wsID, rec, 0)
			if !ok {
				return
			}
			for _, g := range out.Grants {
				if g.SubjectType == req.SubjectType && g.SubjectID == subjectID && g.Level == req.Level && g.Live {
					writeJSON(w, 200, out)
					return
				}
			}
		}
		if !slices.Equal(held, want) {
			replyError(w, 409, "Direct access changed. Check the current levels before trying again.")
			return
		}
		if replace && slices.Contains(held, pageGrantWrite) && req.Level != pageGrantWrite {
			if err := releaseReplacedGrantLease(r.Context(), tx, rec.ID, req.SubjectType, subjectID); err != nil {
				replyInternalError(w, h.logger, "release replaced editor grant", err)
				return
			}
		}
	}
	result, err := tx.ExecContext(r.Context(), `
		INSERT INTO page_grants (page_id, subject_type, subject_id, level, panel_ids, granted_by_user_id, granted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (page_id, subject_type, subject_id, level) DO UPDATE SET
			panel_ids          = excluded.panel_ids,
			granted_by_user_id = excluded.granted_by_user_id,
			granted_at         = excluded.granted_at,
			retired_at         = NULL`,
		rec.ID, req.SubjectType, subjectID, req.Level, panelJSON, user.ID, now)
	if err := requirePageGrantRows(result, err, 1); err != nil {
		replyInternalError(w, h.logger, "insert page grant", err)
		return
	}

	after := pageGrantSnapshot{PageID: rec.ID, SubjectType: req.SubjectType, SubjectID: subjectID, Level: req.Level, GrantedBy: user.ID, GrantedAt: now}
	if panelJSON != nil {
		after.PanelIDs = sql.NullString{String: panelJSON.(string), Valid: true}
	}
	var previous *pageGrantSnapshot
	expected := make([]pageGrantSnapshot, 0, len(before)+1)
	changed := 1
	for _, g := range before {
		if g.SubjectType == req.SubjectType && g.SubjectID == subjectID {
			if g.Level == req.Level {
				previous = &g
				continue
			}
			if replaced != nil && g.Level != pageGrantProduce {
				result, err := tx.ExecContext(r.Context(), `DELETE FROM page_grants WHERE page_id=? AND subject_type=? AND subject_id=? AND level=?`, rec.ID, g.SubjectType, g.SubjectID, g.Level)
				if err := requirePageGrantRows(result, err, 1); err != nil {
					replyInternalError(w, h.logger, "replace page grant", err)
					return
				}
				changed++
				continue
			}
		}
		expected = append(expected, g)
	}
	expected = append(expected, after)
	entry := pageGrantChangeEntry(journal.EntryPageGrantAdded, wsID, user, rec, req.SubjectType, subjectID, subjectRef, req.Level, panels)
	if len(replaced) > 0 {
		entry.Payload["previous_grants"] = replaced
	}
	if err := h.commitPageGrantMutation(r.Context(), tx, rec, user.ID, "", "", expected, []pageGrantChange{{entry, previous, &after}}); err != nil {
		if errors.Is(err, errPageGrantIssuerNotCurrent) {
			replyError(w, http.StatusForbidden, pageGrantAdminRefusal)
		} else {
			replyInternalError(w, h.logger, "commit page grant", err)
		}
		return
	}

	r = r.WithContext(context.WithValue(r.Context(), pageAuthReaderKey{}, (*sql.Tx)(nil)))
	out, ok := h.grantsDocument(w, r, wsID, rec, changed)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ── 3. Revoke — DELETE /api/v1/pages/{slug}/grants ─────────────────────────

// DeleteGrant withdraws a subject's grants. The subject rides on the query
// string (`?subject_type=agent&subject=watcher[&level=produce]`) rather than
// in a body: a DELETE body is optional in HTTP and proxies drop it, and a
// revoke that arrives with its subject silently missing would delete either
// nothing or everything — both unacceptable for the one operation an operator
// runs when something has gone wrong.
//
// `level` is optional, and omitting it revokes every level the subject holds.
// §7.1b's own example is `crewship page revoke <slug> --agent <agent-slug>`
// with no level, and that has to mean "this agent no longer reaches this
// page", not "guess which of its three grants I meant".
func (h *PageHandler) DeleteGrant(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if isAgent, reason := pageGrantCallerIsAgent(r); isAgent {
		replyError(w, http.StatusForbidden, reason)
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	rec, ok := h.grantPage(w, r, wsID)
	if !ok {
		return
	}
	if !h.mayAdministerGrants(r.Context(), wsID, user.ID, RoleFromContext(r.Context()), rec) {
		h.refusePageAction(w, r, rec, pageGrantAdminRefusal, "")
		return
	}

	q := r.URL.Query()
	subjectType := strings.ToLower(strings.TrimSpace(q.Get("subject_type")))
	subject := strings.TrimSpace(q.Get("subject"))
	level := strings.ToLower(strings.TrimSpace(q.Get("level")))

	if !validPageSubjectType(subjectType) {
		replyError(w, http.StatusBadRequest,
			`subject_type must be "user", "crew", "agent" or "workspace"`)
		return
	}
	if subject == "" && subjectType != pageSubjectWorkspace {
		replyError(w, http.StatusBadRequest, "subject is required: the user, crew or agent to revoke")
		return
	}
	if level != "" && !validPageGrantLevel(level) {
		replyError(w, http.StatusBadRequest,
			`level must be "read", "comment", "propose", "produce" or "write", or be omitted to revoke every level this subject holds`)
		return
	}

	tx, r, rec, ok := h.beginPageGrantMutation(w, r, wsID)
	if !ok {
		return
	}
	defer tx.Rollback()
	if !h.privateAgentShare(w, r, rec, user, subjectType, level) {
		return
	}

	// Read the stored rows BEFORE resolving the subject, because a revoke must
	// work on a subject that no longer resolves.
	//
	// resolveGrantSubject answers "who in this workspace is this", which is the
	// right question when ISSUING a grant and the wrong one when removing it: a
	// user JOINs workspace_members, a crew and an agent require deleted_at IS
	// NULL. So the moment the subject left, the grant became un-revocable — the
	// owner asking to remove it got a 400 saying no such member, the row stayed,
	// it still reported live because liveness is derived from the ISSUER, and
	// re-adding that user at any role restored their access immediately.
	//
	// Cleaning up after somebody who has gone is exactly when an owner reaches
	// for this endpoint. It resolves if it can — the label is nicer in the
	// journal and the 404 — and falls back to matching the stored subject
	// verbatim when it cannot.
	records, err := readPageGrantSubject(r.Context(), tx, rec.ID, "", "")
	if err != nil {
		replyInternalError(w, h.logger, "load page grants for revoke", err)
		return
	}

	subjectID, subjectRef, resolveErr := h.resolveGrantSubjectQuietly(r.Context(), wsID, subjectType, subject)
	switch {
	case errors.Is(resolveErr, sql.ErrNoRows):
		subjectID, subjectRef = "", subject
	case errors.Is(resolveErr, errPageGrantSubjectAmbiguous):
		replyError(w, http.StatusBadRequest, errPageGrantSubjectAmbiguous.Error())
		return
	case resolveErr != nil:
		replyInternalError(w, h.logger, "resolve grant subject for revoke", resolveErr)
		return
	}

	// The journal entry names the level that was actually removed, and "removed
	// nothing" has to be distinguishable from "removed three levels" in the
	// response as well as in the audit trail.
	var removed, expected []pageGrantSnapshot
	for _, g := range records {
		matches := g.SubjectType == subjectType &&
			(g.SubjectType == pageSubjectWorkspace || grantRowMatchesSubject(pageGrantRecord{SubjectID: g.SubjectID}, subjectID, subject)) &&
			(level == "" || g.Level == level)
		if matches {
			removed = append(removed, g)
		} else {
			expected = append(expected, g)
		}
	}
	if len(removed) == 0 {
		replyError(w, http.StatusNotFound, fmt.Sprintf(
			"page %q has no %s grant for %s/%s", rec.Slug, pageGrantLevelPhrase(level), subjectType, subjectRef))
		return
	}

	// Delete the rows that actually matched, by their stored subject_id, rather
	// than by a subject the resolver may not have been able to name. `removed`
	// is non-empty here, so this cannot become an unbounded delete.
	for _, g := range removed {
		result, err := tx.ExecContext(r.Context(), `DELETE FROM page_grants WHERE page_id=? AND subject_type=? AND subject_id=? AND level=?`,
			rec.ID, g.SubjectType, g.SubjectID, g.Level)
		if err := requirePageGrantRows(result, err, 1); err != nil {
			replyInternalError(w, h.logger, "delete page grant", err)
			return
		}
	}

	var changes []pageGrantChange
	for _, g := range removed {
		var panels []string
		if g.PanelIDs.Valid {
			// The exact stored scope is still retained in previous_grant even
			// when its JSON is unreadable and therefore grants no use-time access.
			_ = json.Unmarshal([]byte(g.PanelIDs.String), &panels)
		}
		entry := pageGrantChangeEntry(journal.EntryPageGrantRemoved, wsID, user, rec, g.SubjectType, g.SubjectID, subjectRef, g.Level, panels)
		changes = append(changes, pageGrantChange{entry, &g, nil})
	}
	if err := h.commitPageGrantMutation(r.Context(), tx, rec, user.ID, "", "", expected, changes); err != nil {
		if errors.Is(err, errPageGrantIssuerNotCurrent) {
			replyError(w, http.StatusForbidden, pageGrantAdminRefusal)
		} else {
			replyInternalError(w, h.logger, "commit page grant removal", err)
		}
		return
	}

	r = r.WithContext(context.WithValue(r.Context(), pageAuthReaderKey{}, (*sql.Tx)(nil)))
	out, ok := h.grantsDocument(w, r, wsID, rec, len(removed))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ── Shared ─────────────────────────────────────────────────────────────────

const pageGrantAdminRefusal = "only the page owner or a workspace admin may read or change this page's grants; " +
	"a `write` grant rearranges the page, it does not widen who reaches it (§7.1 rule 3)"

// pageGrantLevelPhrase renders the level for a message, where an omitted level
// means "any".
func pageGrantLevelPhrase(level string) string {
	if level == "" {
		return "matching"
	}
	return level
}

// trimPageGrantPanels drops blanks and duplicates, preserving the order the
// caller wrote — the scope is read by people as well as by code.
func trimPageGrantPanels(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// grantPage loads the page named in the path, answering 404 the same way every
// other page route does.
func (h *PageHandler) grantPage(w http.ResponseWriter, r *http.Request, wsID string) (*pageRecord, bool) {
	slug := r.PathValue("slug")
	rec, err := h.loadPage(r.Context(), wsID, slug)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, fmt.Sprintf("page %q not found", slug))
			return nil, false
		}
		replyInternalError(w, h.logger, "load page for grants", err)
		return nil, false
	}
	// PUT and DELETE narrow a private Craft document further (privateAgentShare).
	if rec.PrivateAudience && r.Method != http.MethodGet && !privateAgentPage(rec) {
		replyError(w, 409, privateAudienceRefusal)
		return nil, false
	}
	if r.Method == http.MethodGet && !h.auditPrivateOwnerAccess(w, r, rec) {
		return nil, false
	}
	return rec, true
}

// mayAdministerGrants answers §7.1 rule 3's "Grants are issued by the page
// owner or by a workspace ADMIN/OWNER" — for every level except agent Edit,
// which mayDelegateAgentEdit narrows to the owner (R71 §0.14/1).
//
// It does not consult page_grants, and that omission is the rule: authority to
// widen access is not itself grantable, or the first grant issued would be the
// last one the owner controls. It is also the predicate the resolver
// re-evaluates at USE time for the ISSUER of every stored grant
// (pages_grants_authz.go) — the same standing, asked twice, once when the
// grant is written and once every time it is read.
func (h *PageHandler) mayAdministerGrants(ctx context.Context, wsID, userID, role string, rec *pageRecord) bool {
	if rec.PrivateAudience {
		return privatePageCustodian(rec, &pageViewer{UserID: userID, Role: role})
	}
	if canRole(role, "manage") {
		return true
	}
	return h.isPageOwner(ctx, wsID, userID, rec)
}

// pageGrantDelegatesToAgents names the grants that delegate Edit to agents:
// agent write and produce, and crew produce, which its agents and routines
// push with. Keep it equal to agentEditIssuerNotOwnerSQL's predicate.
func pageGrantDelegatesToAgents(subjectType, level string) bool {
	switch subjectType {
	case pageSubjectAgent:
		return level == pageGrantWrite || level == pageGrantProduce
	case "crew":
		return level == pageGrantProduce
	}
	return false
}

// pageAgentEditOwnerOnlyRefusal and pageAgentEditInertReason state R71
// §0.14/1 where a person reads them: on the refused PUT, and on a stored row
// the rule has made inert.
const (
	pageAgentEditOwnerOnlyRefusal = "only the artifact's owner can delegate Edit (write) or data Edit (produce) to an agent or an agent's crew; " +
		"a workspace admin can grant an agent read and a crew read or write, or ask the owner to grant write or produce"
	pageAgentEditInertReason = "only the artifact's owner can delegate Edit (write) or data Edit (produce) to an agent or an agent's crew, and this grant " +
		"was not issued by the page's current owner (or its issuer stopped owning the page), so it has ended for good; " +
		"the owner must issue a new grant"
)

// mayDelegateAgentEdit applies the ownership rule in R71 §0.14/1, which overrides §0.3/4. The
// owning user, or a member of the owning crew. A workspace ADMIN/OWNER role
// reads everything with audit and administers ordinary grants, but "read,
// edit and grant access are different capabilities" and delegating Edit to
// an agent is not implied by a workspace role. It gates agent write and
// produce: produce pushes the artifact's data, which is Edit of its data.
// Widening this to admins needs the owner's explicit approval. The use-time
// twin is agentEditIssuerNotOwnerSQL (pages_grants_authz.go), and migration
// 20261109132621 retires non-owner-issued rows for good.
func (h *PageHandler) mayDelegateAgentEdit(ctx context.Context, wsID, userID string, rec *pageRecord) bool {
	if rec == nil || rec.PrivateAudience && !privateAgentPage(rec) {
		return false
	}
	return h.pageOwnerForDelegation(ctx, wsID, userID, rec)
}

// pageOwnerForDelegation is ownership as delegation to an agent reads it: the
// owning user, or a member of the owning crew while that crew is not deleted.
// A deleted crew owns nothing it can hand an agent. The SQL twins are
// agentEditIssuerNotOwnerSQL and the triggers of migration 20261109132621.
// isPageOwner, pageGrantIssuerCurrent and the issuer_standing arm of the view
// page_grant_verdicts (migration 20261119163553) read the same rule (#5259).
func (h *PageHandler) pageOwnerForDelegation(ctx context.Context, wsID, userID string, rec *pageRecord) bool {
	if userID == "" {
		return false
	}
	if rec.OwnerUserID != "" {
		return rec.OwnerUserID == userID
	}
	if rec.OwnerCrewID == "" {
		return false
	}
	var owner bool
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crew_members cm JOIN crews c ON c.id=cm.crew_id
		WHERE cm.crew_id=? AND cm.user_id=? AND c.workspace_id=? AND c.deleted_at IS NULL)`, rec.OwnerCrewID, userID, wsID).Scan(&owner)
	return err == nil && owner
}

// agentRunMayWrite is R71 §0.14/1 and §0.3/4 at use time for an agent RUN —
// an agent acting on a human's original request — that writes an artifact.
// See humanAgentMayWrite.
func (h *PageHandler) agentRunMayWrite(ctx context.Context, wsID, pageID string, run *artifactRunAuthority) bool {
	if run == nil {
		return false
	}
	return h.humanAgentMayWrite(ctx, wsID, pageID, run.HumanUserID, run.AgentID)
}

// humanAgentMayWrite: an agent working for a human may borrow that human's
// write only while the human OWNS the page (the owning user, or a member of
// the owning crew). Editing the page through a workspace ADMIN/OWNER role or a
// human Edit grant is not a right to delegate Edit, so otherwise the agent
// writes only with its own live write grant, which only the owner can issue
// (agentEditIssuerNotOwnerSQL). A private page admits only its owner: no
// grant reaches it. Reads are not decided here.
func (h *PageHandler) humanAgentMayWrite(ctx context.Context, wsID, pageID, humanID, agentID string) bool {
	if humanID == "" || agentID == "" {
		return false
	}
	rec := &pageRecord{ID: pageID}
	if err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT coalesce(owner_user_id,''),coalesce(owner_crew_id,''),private_audience FROM pages WHERE workspace_id=? AND id=?`, wsID, pageID).Scan(&rec.OwnerUserID, &rec.OwnerCrewID, &rec.PrivateAudience); err != nil {
		return false
	}
	if h.pageOwnerForDelegation(ctx, wsID, humanID, rec) {
		return true
	}
	return !rec.PrivateAudience && h.agentMayEditSpec(ctx, wsID, rec, agentID)
}

// pagePanelIDs is the set of panel ids on this page, for validating a produce
// scope.
func (h *PageHandler) pagePanelIDs(ctx context.Context, wsID string, rec *pageRecord) (map[string]bool, error) {
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `SELECT pp.panel_id FROM page_panels pp JOIN pages p ON p.id=pp.page_id JOIN crews c ON c.id=pp.owner_crew_id WHERE p.workspace_id=? AND p.id=?`, wsID, rec.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

var errPageGrantSubjectAmbiguous = errors.New("grant subject reference matches more than one live subject; use an unambiguous ID or reference")

// resolveGrantSubject turns a typed reference into a stored id and the label
// to show it under.
//
//   - user: an email or a user id, and the user must be a member of THIS
//     workspace. Granting page access to somebody with no workspace membership
//     would be an ACL row that nothing else in the product honours.
//   - crew / agent: a slug or an id, alive, in this workspace.
//
// A miss is 400 with the reference echoed, never a silent no-op row: a grant
// to a subject that does not exist is exactly the kind of thing an operator
// believes worked.
func (h *PageHandler) resolveGrantSubject(w http.ResponseWriter, r *http.Request, wsID, subjectType, ref string) (id, label string, ok bool) {
	var err error
	var matches int
	switch subjectType {
	case pageSubjectWorkspace:
		// Everyone in this workspace: no row to resolve, an empty id by
		// definition, and the label is the word itself.
		return "", pageSubjectWorkspace, true
	case pageSubjectUser:
		err = h.pageAuthReader(r.Context()).QueryRowContext(r.Context(), `
			SELECT u.id, u.email, COUNT(*) OVER ()
			FROM users u
			JOIN workspace_members wm ON wm.user_id = u.id AND wm.workspace_id = ?
			WHERE u.id = ? OR lower(u.email) = lower(?)`, wsID, ref, ref).Scan(&id, &label, &matches)
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusBadRequest, fmt.Sprintf(
				"no member of this workspace matches user %q", ref))
			return "", "", false
		}
	case pageSubjectCrew:
		err = h.pageAuthReader(r.Context()).QueryRowContext(r.Context(), `
			SELECT id, slug, COUNT(*) OVER () FROM crews
			WHERE workspace_id = ? AND (id = ? OR slug = ?) AND deleted_at IS NULL`, wsID, ref, ref).Scan(&id, &label, &matches)
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusBadRequest, fmt.Sprintf(
				"crew/%s does not exist in this workspace", ref))
			return "", "", false
		}
	case pageSubjectAgent:
		err = h.pageAuthReader(r.Context()).QueryRowContext(r.Context(), `
			SELECT id, slug, COUNT(*) OVER () FROM agents
			WHERE workspace_id = ? AND (id = ? OR slug = ?) AND deleted_at IS NULL`, wsID, ref, ref).Scan(&id, &label, &matches)
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusBadRequest, fmt.Sprintf(
				"agent/%s does not exist in this workspace", ref))
			return "", "", false
		}
	default:
		replyError(w, http.StatusBadRequest, `subject_type must be "user", "crew", "agent" or "workspace"`)
		return "", "", false
	}
	if err == nil && matches != 1 {
		replyError(w, http.StatusBadRequest, errPageGrantSubjectAmbiguous.Error())
		return "", "", false
	}
	if err != nil {
		replyInternalError(w, h.logger, "resolve grant subject", err)
		return "", "", false
	}
	return id, label, true
}

// grantSubjectLabel renders a stored subject id back as the reference a person
// typed. A subject whose row has since disappeared is shown as its bare id
// rather than omitted — the grant is still there, and hiding the row it points
// at would make the listing lie about what the page's ACL contains.
func (h *PageHandler) grantSubjectLabel(ctx context.Context, wsID, subjectType, subjectID string) string {
	var label string
	var err error
	switch subjectType {
	case pageSubjectWorkspace:
		return pageSubjectWorkspace
	case pageSubjectUser:
		err = h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT email FROM users WHERE id = ?`, subjectID).Scan(&label)
	case pageSubjectCrew:
		err = h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT slug FROM crews WHERE id = ? AND workspace_id = ?`, subjectID, wsID).Scan(&label)
	case pageSubjectAgent:
		err = h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT slug FROM agents WHERE id = ? AND workspace_id = ?`, subjectID, wsID).Scan(&label)
	}
	if err != nil || strings.TrimSpace(label) == "" {
		return subjectID
	}
	return label
}

// grantsDocument builds the response envelope: the page's whole ACL, with the
// use-time verdict on every row.
func (h *PageHandler) grantsDocument(w http.ResponseWriter, r *http.Request, wsID string, rec *pageRecord, changed int) (*pageGrantsWire, bool) {
	records, err := h.loadPageGrantRecords(r.Context(), wsID, rec)
	if err != nil {
		replyInternalError(w, h.logger, "load page grants", err)
		return nil, false
	}
	out := &pageGrantsWire{Page: rec.Slug, Grants: make([]pageGrantWire, 0, len(records)), Changed: changed}
	if user := UserFromContext(r.Context()); user != nil {
		out.CanDelegateAgentEdit = h.mayDelegateAgentEdit(r.Context(), wsID, user.ID, rec)
		if out.CreatorAgent, err = h.craftCreatorAgent(r.Context(), wsID, user.ID, rec); err != nil {
			replyInternalError(w, h.logger, "load the agent that made the document", err)
			return nil, false
		}
	}
	issuers := map[string]string{}
	for _, g := range records {
		issuer, seen := issuers[g.GrantedBy]
		if !seen {
			issuer = h.grantSubjectLabel(r.Context(), wsID, pageSubjectUser, g.GrantedBy)
			issuers[g.GrantedBy] = issuer
		}
		out.Grants = append(out.Grants, pageGrantWire{
			SubjectType:     g.SubjectType,
			Subject:         h.grantSubjectLabel(r.Context(), wsID, g.SubjectType, g.SubjectID),
			SubjectID:       g.SubjectID,
			Level:           g.Level,
			Panels:          g.PanelIDs,
			GrantedBy:       issuer,
			GrantedByUserID: g.GrantedBy,
			GrantedAt:       g.GrantedAt,
			Live:            g.Live,
			InertReason:     g.inertReason(),
		})
	}
	return out, true
}

// pageGrantChangeEntry preserves the existing event family and public fields.
// Its caller adds exact old/new records and appends on the mutation transaction.
func pageGrantChangeEntry(entryType journal.EntryType,
	wsID string, actor *AuthUser, rec *pageRecord,
	subjectType, subjectID, subjectRef, level string, panels []string) journal.Entry {
	verb, preposition := "granted", "to"
	if entryType == journal.EntryPageGrantRemoved {
		verb, preposition = "revoked", "from"
	}
	payload := map[string]any{
		"page":          rec.Slug,
		"page_id":       rec.ID,
		"subject_type":  subjectType,
		"subject_id":    subjectID,
		"subject":       subjectRef,
		"level":         level,
		"actor_user_id": actor.ID,
	}
	if len(panels) > 0 {
		payload["panels"] = panels
	}
	if rec.PrivateAudience {
		// Identifiers only: members who read the journal learn neither the
		// document's name nor the agent's.
		delete(payload, "page")
		delete(payload, "subject")
		return journal.Entry{WorkspaceID: wsID, Type: entryType, Severity: journal.SeverityInfo, ActorType: journal.ActorUser, ActorID: actor.ID,
			Summary: "An agent's access to a private document was " + verb, Payload: payload}
	}
	return journal.Entry{
		WorkspaceID: wsID,
		Type:        entryType,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorUser,
		ActorID:     actor.ID,
		Summary: fmt.Sprintf("%s %s %s on page %s %s %s/%s",
			actor.Email, verb, level, rec.Slug, preposition, subjectType, subjectRef),
		Payload: payload,
	}
}

// resolveGrantSubjectQuietly is resolveGrantSubject without the HTTP reply: it
// answers "who is this, if anyone" and lets the caller decide what an
// unresolvable subject means. Issuing a grant needs the refusal;
// revoking one needs the fallback.
func (h *PageHandler) resolveGrantSubjectQuietly(ctx context.Context, wsID, subjectType, ref string) (id, label string, err error) {
	var matches int
	switch subjectType {
	case pageSubjectWorkspace:
		return "", pageSubjectWorkspace, nil
	case pageSubjectUser:
		// lower(...) on both sides, matching the ISSUING path exactly. users.email
		// carries no COLLATE NOCASE, so a grant issued as `Alice@Example.com`
		// could not be revoked with that same string — the asymmetry between
		// issue and revoke being the very failure this function exists to end.
		err = h.pageAuthReader(ctx).QueryRowContext(ctx, `
			SELECT u.id, u.email, COUNT(*) OVER () FROM users u
			JOIN workspace_members wm ON wm.user_id = u.id AND wm.workspace_id = ?
			WHERE u.id = ? OR lower(u.email) = lower(?)`, wsID, ref, ref).Scan(&id, &label, &matches)
	case pageSubjectCrew:
		err = h.pageAuthReader(ctx).QueryRowContext(ctx, `
			SELECT id, slug, COUNT(*) OVER () FROM crews
			WHERE workspace_id = ? AND (id = ? OR slug = ?) AND deleted_at IS NULL`, wsID, ref, ref).Scan(&id, &label, &matches)
	case pageSubjectAgent:
		err = h.pageAuthReader(ctx).QueryRowContext(ctx, `
			SELECT id, slug, COUNT(*) OVER () FROM agents
			WHERE workspace_id = ? AND (id = ? OR slug = ?) AND deleted_at IS NULL`, wsID, ref, ref).Scan(&id, &label, &matches)
	default:
		return "", "", sql.ErrNoRows
	}
	// sql.ErrNoRows means genuinely unresolvable — a departed user, a deleted
	// crew — and the caller falls back to matching the stored subject verbatim.
	// Any OTHER error is a failure to look, not an answer: collapsing the two
	// turns a transient database fault into a confident 404 telling an owner
	// they hold no grant for somebody they can see in the list.
	if err == nil && matches != 1 {
		return "", "", errPageGrantSubjectAmbiguous
	}
	return id, label, err
}

// grantRowMatchesSubject decides whether a stored grant is the one the caller
// asked to revoke.
//
// Two ways in, and the second is the point: by the resolved id when the subject
// still exists, and by the raw string the caller typed when it does not. A
// departed user is revoked by the id or email the grant was issued under —
// which is what an owner has in front of them, since it is what `page grants`
// prints.
func grantRowMatchesSubject(g pageGrantRecord, resolvedID, raw string) bool {
	if resolvedID != "" && g.SubjectID == resolvedID {
		return true
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	// The record carries only the stored id — the human label is resolved for
	// display and is not on the row — so an id is what a fallback can match.
	// `page grants` prints it, which is where an owner cleaning up after a
	// departure gets it from.
	return strings.EqualFold(g.SubjectID, raw)
}
