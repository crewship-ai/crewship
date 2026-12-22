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
// journal gets an entry each time a rule matched. The inbox gets one message per
// person for each approval of the rule: approving it again starts a new one, so
// a second stop is reported again.
//
// A public mark is asked about on every view of a link, so its journal entry is
// written once too, with the message.
func (h *PageHandler) reportPageRuleHeld(ctx context.Context, wsID string, rec *pageRecord, r pageRule, record pageRuleRecord) string {
	reason := pageRuleHeldReason(r, record.author)
	source := strings.Join([]string{"page-rule-held", rec.ID, r.PanelID, r.Kind, r.Fingerprint, record.setAt, record.author.UserID}, ":")
	panelCrewID, err := h.panelOwnerCrew(ctx, rec.ID, r.PanelID)
	if err != nil {
		h.warnRuleNotice(rec, r, err)
	}
	var told bool
	if err := h.db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM inbox_items
		 WHERE workspace_id = ? AND kind = ? AND substr(source_id, 1, length(?)) = ?)`,
		wsID, inbox.KindMessage, source, source).Scan(&told); err != nil {
		h.warnRuleNotice(rec, r, err)
	}
	if !told || r.Kind != pageRulePublic {
		h.journalPageRuleHeld(ctx, wsID, panelCrewID, rec, r, reason)
	}
	if told {
		return reason
	}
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

func (h *PageHandler) warnRuleNotice(rec *pageRecord, r pageRule, err error) {
	if h.logger != nil {
		h.logger.Warn("pages: reporting a held rule failed", "page", rec.Slug, "panel", r.PanelID, "error", err)
	}
}

func (h *PageHandler) journalPageRuleHeld(ctx context.Context, wsID, panelCrewID string, rec *pageRecord, r pageRule, reason string) {
	if h.journal == nil {
		return
	}
	if _, err := h.journal.Emit(ctx, journal.Entry{
		WorkspaceID: wsID,
		CrewID:      panelCrewID,
		Type:        journalPageRuleHeld,
		Severity:    journal.SeverityWarn,
		ActorType:   journal.ActorSystem,
		ActorID:     "pages",
		Summary:     fmt.Sprintf("page %s: %s", rec.Slug, reason),
		Payload: map[string]any{
			"page": rec.Slug, "page_id": rec.ID, "panel": r.PanelID,
			"rule": r.Kind, "target": r.Target, "reason": reason,
		},
	}); err != nil {
		h.warnRuleNotice(rec, r, err)
	}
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

func pageRuleHeldReason(r pageRule, author pageRuleAuthor) string {
	action := "create issues in crew/" + r.Target
	switch r.Kind {
	case pageRuleRefresh:
		action = fmt.Sprintf("run routine %q", r.Target)
	case pageRulePublic:
		action = "publish this page and see the panel"
	}
	who := "the person who set it is not an active member who may " + action
	switch {
	case author.CrewID != "":
		who = "the crew whose agent set it may not " + action
	case author.UserID == "":
		who = "there is no record of a person who set it"
	}
	if r.Kind == pageRulePublic {
		return fmt.Sprintf("panel %q is marked public but is not shown on public links: %s", r.PanelID, who)
	}
	return fmt.Sprintf("the %s rule on panel %q did not act: %s", r.Kind, r.PanelID, who)
}

func pageRuleNotice(rec *pageRecord, r pageRule, reason string) inbox.Item {
	title := fmt.Sprintf("A rule on %s/%s did not act", rec.Slug, r.PanelID)
	who := "create issues"
	switch r.Kind {
	case pageRuleRefresh:
		who = "run routines"
	case pageRulePublic:
		title = fmt.Sprintf("Panel %s/%s is not on public links", rec.Slug, r.PanelID)
		who = "publish this page"
	}
	return inbox.Item{
		Title: title,
		BodyMD: fmt.Sprintf("On page **%s**, %s.\n\nTo turn it on again, someone who may %s can save the page's panels "+
			"once more without changing them (`crewship page update %s --file page.yaml`), or remove the setting and add it back.",
			rec.Slug, reason, who, rec.Slug),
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
		BodyMD: fmt.Sprintf("A rule on a panel of **%s** that you cannot open is on hold, because the person who set it "+
			"may no longer do so. Ask a workspace admin to look at it.", rec.Slug),
		Payload: map[string]any{"page": rec.Slug, "page_id": rec.ID},
	}
}
