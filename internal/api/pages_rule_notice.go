package api

// Pages — telling the page's owner about a rule that is held
// (pages_rule_rights.go, docs/specs/pages.md §7.1d).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
)

// reportPageRuleHeld says why a rule does not act and returns the reason. The
// journal and the audit log get an entry each time a rule matched. The inbox gets
// one message per person for each stop: approving the rule again, or its author
// getting the right back and losing it, starts a new one.
//
// A public mark is asked about on every view of a link, so it is reported once
// per stop everywhere, and a message that could not be written then is not tried
// again. For the other rules the next match tries it again.
func (h *PageHandler) reportPageRuleHeld(ctx context.Context, wsID string, rec *pageRecord, r pageRule, record pageRuleRecord) string {
	reason := pageRuleHeldReason(r, record)
	standing, err := h.pageRuleAuthorStanding(ctx, wsID, rec, record.author)
	if err != nil {
		h.warnRuleNotice(rec, r, err)
		return reason
	}
	source := strings.Join([]string{"page-rule-held", rec.ID, r.PanelID, r.Kind, r.Fingerprint, record.setAt, record.author.UserID, standing}, ":")
	if record.author != (pageRuleAuthor{}) && record.targetCrewID != r.TargetCrewID {
		source += ":" + r.TargetCrewID
	}
	panelCrewID, err := h.panelOwnerCrew(ctx, rec.ID, r.PanelID)
	if err != nil {
		h.warnRuleNotice(rec, r, err)
	}
	if r.Kind == pageRulePublic {
		var told bool
		if err := h.db.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM inbox_items
			 WHERE workspace_id = ? AND kind = ? AND substr(source_id, 1, length(?)) = ?)`,
			wsID, inbox.KindMessage, source, source).Scan(&told); err != nil {
			h.warnRuleNotice(rec, r, err)
		}
		if told {
			return reason
		}
	}
	h.recordPageRuleHeld(ctx, wsID, rec, r, reason)
	recipients, err := h.pageRuleNoticeRecipients(ctx, wsID, rec)
	if err != nil {
		h.warnRuleNotice(rec, r, err)
		return reason
	}
	for _, to := range recipients {
		item := pageRuleNotice(rec, r, reason)
		if to.UserID != "" {
			sees, err := h.memberSeesPanelOf(ctx, wsID, to.UserID, panelCrewID)
			if err != nil {
				h.warnRuleNotice(rec, r, err)
			}
			if !sees {
				item = pageRuleNoticeWithoutDetails(rec)
			}
		}
		item.WorkspaceID, item.Kind = wsID, inbox.KindMessage
		item.SourceID = source + ":" + to.UserID + to.Role
		item.TargetUserID, item.TargetRole = to.UserID, to.Role
		item.SenderType, item.SenderName, item.Priority = "system", "Pages", "high"
		if err := inbox.Insert(ctx, h.db, h.logger, item); err != nil {
			h.warnRuleNotice(rec, r, err)
		}
	}
	return reason
}

// reportPageRulesOnHold tells the people who look after a page that a save left
// rules waiting for them, and returns how many do. It is the
// message the rule's first match would send, so that one adds nothing to the inbox.
func (h *PageHandler) reportPageRulesOnHold(ctx context.Context, wsID string, rec *pageRecord, plan *pageRulePlan, setAt string) int {
	held := 0
	for _, r := range plan.rules {
		if r.onHold {
			held++
			h.reportPageRuleHeld(ctx, wsID, rec, r.pageRule, pageRuleRecord{setAt: setAt})
		}
	}
	return held
}

// pageInternalSaveResponse is the saved page with what its author has to pass on.
type pageInternalSaveResponse struct {
	pageWire
	RulesOnHoldCount   int    `json:"rules_on_hold_count,omitempty"`
	RulesOnHoldMessage string `json:"rules_on_hold_message,omitempty"`
}

func pageRulesOnHoldMessage(held int) string {
	if held == 0 {
		return ""
	}
	return fmt.Sprintf("The page is saved, but %d of its rules (refresh, wake, on_failure or public) are on hold until a person approves them. "+
		"You cannot approve them. Tell the user: open the page in the editor, check each rule listed there and choose Allow. Saving the page approves nothing.", held)
}

func (h *PageHandler) warnRuleNotice(rec *pageRecord, r pageRule, err error) {
	if h.logger != nil {
		h.logger.Warn("pages: reporting a held rule failed", "page", rec.Slug, "panel", r.PanelID, "error", err)
	}
}

// recordPageRuleHeld writes the journal entry, which every member of the
// workspace can read and which says only that a rule of the page is on hold. The
// rest goes to the audit log, which workspace admins read.
func (h *PageHandler) recordPageRuleHeld(ctx context.Context, wsID string, rec *pageRecord, r pageRule, reason string) {
	WriteAuditLog(ctx, h.db, nil, string(journalPageRuleHeld), "page", rec.ID, "", wsID, map[string]any{
		"page": rec.Slug, "panel": r.PanelID, "rule": r.Kind, "target": r.Target, "reason": reason,
	})
	if h.journal == nil {
		return
	}
	if _, err := h.journal.Emit(ctx, journal.Entry{
		WorkspaceID: wsID,
		Type:        journalPageRuleHeld,
		Severity:    journal.SeverityWarn,
		ActorType:   journal.ActorSystem,
		ActorID:     "pages",
		Summary:     "a page rule is on hold",
		Payload:     map[string]any{"page_id": rec.ID},
	}); err != nil {
		h.warnRuleNotice(rec, r, err)
	}
}

// pageRuleAuthorStanding changes whenever the author's standing does, so two
// stops with a recovery between them can be told apart.
func (h *PageHandler) pageRuleAuthorStanding(ctx context.Context, wsID string, rec *pageRecord, author pageRuleAuthor) (string, error) {
	query, args := `SELECT m.access_revision || '/' || COALESCE(u.suspended_at, '') FROM workspace_members m JOIN users u ON u.id = m.user_id
		WHERE m.workspace_id = ? AND m.user_id = ?`, []any{wsID, author.UserID}
	if author.AgentID != "" {
		query, args = `SELECT ? || '/' || COALESCE(a.crew_id, '') || '/' || COALESCE(a.deleted_at, '') || '/' || COALESCE(c.autonomy_set_at, '')
			FROM agents a LEFT JOIN crews c ON c.id = a.crew_id WHERE a.id = ?`, []any{rec.OwnerCrewID, author.AgentID}
	}
	var standing string
	err := h.db.QueryRowContext(ctx, query, args...).Scan(&standing)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return standing, err
}

// panelOwnerCrew is the crew whose members may read the panel, "" when the panel
// is gone.
func (h *PageHandler) panelOwnerCrew(ctx context.Context, pageID, panelID string) (string, error) {
	var crewID string
	err := h.db.QueryRowContext(ctx,
		`SELECT owner_crew_id FROM page_panels WHERE page_id = ? AND panel_id = ?`, pageID, panelID).Scan(&crewID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return crewID, err
}

// pageRuleNoticeRecipient is one person, or a workspace role.
type pageRuleNoticeRecipient struct{ UserID, Role string }

// pageRuleNoticeRecipients is who looks after the page: its user owner, or the
// people who manage its owning crew (the ones who may publish it). An inbox item
// can name one person or a workspace role, not a crew, so each manager gets
// their own. When none of them is an active member it goes to workspace admins,
// who may open every page, and for a private one to the workspace OWNER.
func (h *PageHandler) pageRuleNoticeRecipients(ctx context.Context, wsID string, rec *pageRecord) ([]pageRuleNoticeRecipient, error) {
	admins := []pageRuleNoticeRecipient{{Role: "ADMIN"}}
	if rec.PrivateAudience {
		admins[0].Role = "OWNER"
	}
	if rec.OwnerUserID != "" {
		_, err := h.liveContentHumanRole(ctx, wsID, rec.OwnerUserID)
		if errors.Is(err, sql.ErrNoRows) {
			return admins, nil
		}
		return []pageRuleNoticeRecipient{{UserID: rec.OwnerUserID}}, err
	}
	members, err := h.workspaceMemberIDs(ctx, wsID)
	if err != nil {
		return nil, err
	}
	var out []pageRuleNoticeRecipient
	for _, id := range members {
		role, err := h.liveContentHumanRole(ctx, wsID, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// An admin may publish any page; one outside the crew does not manage it.
		if canRole(role, "manage") && !h.isPageOwner(ctx, wsID, id, rec) {
			continue
		}
		manages, err := h.mayPublishPage(ctx, wsID, id, role, rec)
		if err != nil {
			return nil, err
		}
		if manages {
			out = append(out, pageRuleNoticeRecipient{UserID: id})
		}
	}
	if len(out) == 0 {
		return admins, nil
	}
	return out, nil
}

func (h *PageHandler) workspaceMemberIDs(ctx context.Context, wsID string) ([]string, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT user_id FROM workspace_members WHERE workspace_id = ? ORDER BY user_id`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func pageRuleHeldReason(r pageRule, record pageRuleRecord) string {
	action := "create issues in crew/" + r.Target
	switch r.Kind {
	case pageRuleRefresh:
		action = fmt.Sprintf("run routine %q", r.Target)
	case pageRulePublic:
		action = "publish this page and see the panel"
	}
	who := "the person who set it is not an active member who may " + action
	switch {
	case record.author == pageRuleAuthor{}:
		who = "nobody who may set it has approved it yet"
	case record.targetCrewID != r.TargetCrewID:
		who = "crew/" + r.Target + " is not the crew it was set for any more"
	case record.author.AgentID != "":
		who = "the agent that set it is no longer in the crew that owns the page, or that crew may no longer save pages or " + action + " on its own"
	}
	if r.Kind == pageRulePublic {
		return fmt.Sprintf("panel %q is marked public but is not shown on public links: %s", r.PanelID, who)
	}
	return fmt.Sprintf("the %s rule on panel %q is on hold: %s", r.Kind, r.PanelID, who)
}

func pageRuleNotice(rec *pageRecord, r pageRule, reason string) inbox.Item {
	title := fmt.Sprintf("A rule on %s/%s is on hold", rec.Slug, r.PanelID)
	if r.Kind == pageRulePublic {
		title = fmt.Sprintf("Panel %s/%s is not on public links", rec.Slug, r.PanelID)
	}
	body := fmt.Sprintf("On page **%s**, %s.\n\n**What it does:** %s\n\n**What to do:** open the page in the editor, check the rule and choose **Allow**. "+
		"From then on it acts with your rights. It can be allowed by %s. Saving the page does not turn it on. "+
		"In the CLI: `crewship page rule list %s`. If you do not want the rule, remove it.",
		rec.Slug, reason, r.Effect, pageRuleApprovers(r), rec.Slug)
	if r.Kind == pageRuleOnFailure {
		body += "\n\nAfter that, the rule acts on the next failure, not this one."
	}
	return inbox.Item{
		Title:  title,
		BodyMD: body,
		Payload: map[string]any{
			"page": rec.Slug, "page_id": rec.ID, "panel": r.PanelID,
			"rule": r.Kind, "target": r.Target, "reason": reason,
		},
	}
}

// pageRuleNoticeWithoutDetails is for a recipient the panel itself is withheld
// from: it names the page they look after and nothing about the panel.
func pageRuleNoticeWithoutDetails(rec *pageRecord) inbox.Item {
	return inbox.Item{
		Title: fmt.Sprintf("A rule on page %s is on hold", rec.Slug),
		BodyMD: fmt.Sprintf("A rule on a panel of **%s** that you cannot open is on hold. Someone who can open the panel "+
			"has to check it in the page editor and allow it. Ask a workspace admin.", rec.Slug),
		Payload: map[string]any{"page": rec.Slug, "page_id": rec.ID},
	}
}
