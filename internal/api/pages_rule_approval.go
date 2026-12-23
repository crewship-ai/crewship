package api

// Pages — approving a rule that is on hold (docs/specs/pages.md §7.1d).
//
// An approval names one rule by the content the person was shown: its panel, its
// kind and the hash the page's read gave for it. A rule that has changed since
// has another hash, so an old approval is a conflict and never covers it.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
)

// journalPageRuleApproved names who approved a rule, in the journal and in the
// audit log.
const journalPageRuleApproved = journal.EntryType("page.rule_approved")

const pageRuleApprovalForPeople = "Only a person can approve a page rule. Ask someone who can edit the page to check it and allow it."

// pageRuleApproval is one rule a request approves. Hash comes from the page's
// rules_on_hold.
type pageRuleApproval struct {
	Panel string `json:"panel" yaml:"panel"`
	Rule  string `json:"rule" yaml:"rule"`
	Hash  string `json:"hash" yaml:"hash"`
}

func (a pageRuleApproval) key() pageRuleKey { return pageRuleKey{a.Panel, a.Rule, a.Hash} }

// pageRuleOnHoldWire is a rule that does not act, for somebody who may edit the
// page and see the panel.
type pageRuleOnHoldWire struct {
	Panel      string `json:"panel"`
	PanelTitle string `json:"panel_title,omitempty"`
	Rule       string `json:"rule"`
	Hash       string `json:"hash"`
	// Effect is what the rule does once somebody allows it, Reason why it does not
	// act now.
	Effect        string `json:"effect"`
	Reason        string `json:"reason"`
	CanApprove    bool   `json:"can_approve"`
	WhoCanApprove string `json:"who_can_approve"`
}

func pageRuleApprovers(r pageRule) string {
	switch r.Kind {
	case pageRulePublic:
		return "the page's owner, a manager of the crew that owns it, or a workspace admin"
	case pageRuleRefresh:
		return "someone who can edit this page and run routines, such as a workspace admin"
	}
	return "someone who can edit this page and create issues, such as a workspace admin"
}

func pageRuleApprovalRefusal(r pageRule) string {
	return fmt.Sprintf("You cannot allow the %s rule on panel %q. It can be allowed by %s.", r.Kind, r.PanelID, pageRuleApprovers(r))
}

// checkPageRuleApprovals answers the approvals as a set, or the message for one
// that names no rule of the document the person may see.
func (h *PageHandler) checkPageRuleApprovals(ctx context.Context, wsID string, rules []pageRule, approvals []pageRuleApproval) (map[pageRuleKey]bool, string, error) {
	if len(approvals) == 0 {
		return nil, "", nil
	}
	authorizer, err := h.reviewDefinitionAuthorizer(ctx, wsID)
	if err != nil {
		return nil, "", err
	}
	known := map[pageRuleKey]bool{}
	for _, r := range rules {
		known[r.key()] = authorizer.visible(r.PanelOwner)
	}
	approved := map[pageRuleKey]bool{}
	for _, a := range approvals {
		if !known[a.key()] {
			return nil, fmt.Sprintf("The %s rule you approved on panel %q is not on this page any more, or it has changed. "+
				"Nothing was saved. Open the page again and check its rules.", a.Rule, a.Panel), nil
		}
		approved[a.key()] = true
	}
	return approved, "", nil
}

// auditPageRuleApprovals records who approved what, in the audit log and in the
// chained journal, with the approval itself: without either there is no approval.
// Every member can read the journal, so it names the page, the kind of rule and
// its hash. The panel and the target are in the audit log only.
func auditPageRuleApprovals(ctx context.Context, tx *sql.Tx, pageID string, plan *pageRulePlan, now string) error {
	for _, r := range plan.approved {
		metadata, err := json.Marshal(map[string]string{"page": plan.slug, "panel": r.PanelID, "rule": r.Kind, "target": r.Target, "hash": r.Fingerprint})
		if err != nil {
			return err
		}
		auditID := generateCUID()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audit_logs (id, workspace_id, user_id, action, entity_type, entity_id, metadata, created_at)
			VALUES (?, ?, ?, ?, 'page', ?, ?, ?)`,
			auditID, plan.wsID, plan.userID, string(journalPageRuleApproved), pageID, string(metadata), now); err != nil {
			return err
		}
		announce, err := appendAuthorizationAudit(ctx, tx, plan.journal, journal.Entry{
			WorkspaceID: plan.wsID,
			Type:        journalPageRuleApproved,
			Severity:    journal.SeverityNotice,
			ActorType:   journal.ActorUser,
			ActorID:     plan.userID,
			Summary:     "a page rule was approved",
			Payload:     map[string]any{"page_id": pageID, "rule": r.Kind, "hash": r.Fingerprint, "audit_log_id": auditID},
			Refs:        map[string]any{"entity_type": "page", "entity_id": pageID},
		})
		if err != nil {
			return err
		}
		plan.announce = append(plan.announce, announce)
	}
	return nil
}

// announceApprovals tells the journal's readers about the approvals of a save
// that is committed.
func (p *pageRulePlan) announceApprovals() {
	for _, announce := range p.announce {
		announce()
	}
}

// rulesOnHold lists the planned rules whose author may not do what they do. A
// panel the signed-in person may not see is left out.
func (h *PageHandler) rulesOnHold(ctx context.Context, wsID string, rec *pageRecord, doc *pages.Document, rules []plannedPageRule, userID string) ([]pageRuleOnHoldWire, error) {
	out := []pageRuleOnHoldWire{}
	if len(rules) == 0 || userID == "" {
		return out, nil
	}
	authorizer, err := h.reviewDefinitionAuthorizer(ctx, wsID)
	if err != nil {
		return nil, err
	}
	titles := map[string]string{}
	for _, p := range doc.Spec.Panels {
		titles[p.ID] = p.Title
	}
	listed := map[pageRuleKey]bool{}
	for _, r := range rules {
		if listed[r.key()] || !authorizer.visible(r.PanelOwner) {
			continue
		}
		listed[r.key()] = true
		acts, err := h.pageRuleActs(ctx, wsID, rec, r.pageRuleRecord, r.pageRule)
		if err != nil {
			return nil, err
		}
		if acts {
			continue
		}
		mine, err := h.pageRuleAuthorHolds(ctx, wsID, rec, pageRuleAuthor{UserID: userID}, r.pageRule)
		if err != nil {
			return nil, err
		}
		inScope, who := canScope(ctx, pageRuleScope(r.pageRule)), pageRuleApprovers(r.pageRule)
		if mine && !inScope {
			who = "you, when you sign in to Crewship or use a token with the scope " + pageRuleScope(r.pageRule)
		}
		out = append(out, pageRuleOnHoldWire{Panel: r.PanelID, PanelTitle: titles[r.PanelID], Rule: r.Kind, Hash: r.Fingerprint,
			Effect: r.Effect, Reason: pageRuleHeldReason(r.pageRule, r.pageRuleRecord),
			CanApprove: mine && inScope, WhoCanApprove: who})
	}
	return out, nil
}

// withRulesOnHold adds the rules on hold to a page document, for a caller who may
// edit the page. The rest of the page is correct without the list, so a failure
// does not refuse the page; it says that the list is missing.
func (h *PageHandler) withRulesOnHold(r *http.Request, wsID string, rec *pageRecord, out pageWire) pageWire {
	user := UserFromContext(r.Context())
	if user == nil {
		return out
	}
	held, err := func() ([]pageRuleOnHoldWire, error) {
		var specJSON string
		if err := h.db.QueryRowContext(r.Context(), `SELECT spec_json FROM pages WHERE id = ?`, rec.ID).Scan(&specJSON); err != nil {
			return nil, err
		}
		var doc pages.Document
		if err := json.Unmarshal([]byte(specJSON), &doc); err != nil {
			return nil, err
		}
		rules, err := h.storedPageRules(r.Context(), wsID, rec.ID, specJSON)
		if err != nil {
			return nil, err
		}
		records, err := h.pageRuleRecords(r.Context(), wsID, rec, rules)
		if err != nil {
			return nil, err
		}
		planned := make([]plannedPageRule, 0, len(rules))
		for _, rule := range rules {
			planned = append(planned, plannedPageRule{pageRule: rule, pageRuleRecord: records[rule.key()]})
		}
		return h.rulesOnHold(r.Context(), wsID, rec, &doc, planned, user.ID)
	}()
	if err != nil && h.logger != nil {
		h.logger.Warn("pages: rules on hold not listed", "page", rec.Slug, "error", err)
	}
	out.RulesOnHold, out.RulesOnHoldUnavailable = held, err != nil
	return out
}

// publicationRules is what publishing a candidate does to the page's rules: a
// rule that is not live yet acts for the person who wrote it into the draft, and
// otherwise waits for an approval. draftRevision is 0 for an earlier publication
// brought back, which nobody wrote now.
func (h *PageHandler) publicationRules(ctx context.Context, wsID string, rec *pageRecord, liveSpec string, doc *pages.Document,
	draftRevision int64, userID string, approve []pageRuleApproval) (*pageRulePlan, error) {
	return h.authorizePageRules(ctx, wsID, rec, liveSpec, doc,
		pageRuleSave{UserID: userID, Existing: true, DraftRevision: draftRevision, Approve: approve})
}

// reviewRulesOnHold lists what publicationRules would put on hold, for the person
// reading the review.
func (h *PageHandler) reviewRulesOnHold(ctx context.Context, wsID string, rec *pageRecord, liveSpec, candidateSpec string,
	candidate *reviewCandidateWire, retained bool) ([]pageRuleOnHoldWire, error) {
	user := UserFromContext(ctx)
	if candidate == nil || candidateSpec == "" || user == nil {
		return []pageRuleOnHoldWire{}, nil
	}
	var doc pages.Document
	if err := json.Unmarshal([]byte(candidateSpec), &doc); err != nil {
		return nil, fmt.Errorf("decode candidate definition: %w", err)
	}
	draftRevision := candidate.Revision
	if retained {
		draftRevision = 0
	}
	plan, err := h.publicationRules(ctx, wsID, rec, liveSpec, &doc, draftRevision, user.ID, nil)
	if err != nil {
		return nil, err
	}
	return h.rulesOnHold(ctx, wsID, rec, &doc, plan.rules, user.ID)
}

// draftRuleAuthors names the person who wrote each rule into the project draft,
// when that person may set it now.
//
// It counts only when every retained revision that introduced the rule is such a
// person's and follows the one before it: a rule an agent ever wrote, one copied
// in with the first draft or an import, one written with a CLI token that lacks
// the scope, and one whose origin was trimmed have nobody. Changing or moving a
// rule that has nobody (heldPageRules) leaves it so, unless the live page has that
// rule and it acts (acting).
func (h *PageHandler) draftRuleAuthors(ctx context.Context, wsID string, rec *pageRecord, revision int64, acting map[pageRuleKey]bool) (map[pageRuleKey]pageRuleAuthor, error) {
	revisions, err := h.draftRuleRevisions(ctx, rec.ID, revision)
	if err != nil {
		return nil, err
	}
	crews, err := h.crewIDsBySlug(ctx, wsID)
	if err != nil {
		return nil, err
	}
	authors, nobody := map[pageRuleKey]pageRuleAuthor{}, map[pageRuleKey]bool{}
	var before map[pageRuleKey]bool
	last := int64(-1) // what the first revision introduced cannot be told
	for _, rev := range revisions {
		follows := last >= 0 && rev.number == last+1
		var onHold []pageRuleKey
		for key := range before {
			if nobody[key] && !acting[key] {
				onHold = append(onHold, key)
			}
		}
		held := heldPageRulesOf(onHold, rev.panels)
		for _, r := range withTargetCrews(rev.rules, crews) {
			key := r.key()
			if before[key] && follows {
				continue
			}
			author := pageRuleAuthor{UserID: rev.userID}
			may, err := h.pageRuleAuthorHolds(ctx, wsID, rec, author, r)
			if err != nil {
				return nil, err
			}
			if !may || !follows || held.covers(key) || !canScope(rev.scoped(ctx), pageRuleScope(r)) {
				nobody[key] = true
			}
			authors[key] = author
		}
		before, last = map[pageRuleKey]bool{}, rev.number
		for _, r := range rev.rules {
			before[r.key()] = true
		}
		if !rev.decoded {
			last = -1
		}
	}
	for key := range nobody {
		delete(authors, key)
	}
	return authors, nil
}

// draftRuleRevision is one retained draft revision, reduced to its rules.
type draftRuleRevision struct {
	number  int64
	userID  string
	rules   []pageRule
	panels  map[string]bool
	decoded bool
	// tokenScopes are the scopes of the CLI token that saved it, nil when it was
	// not limited.
	tokenScopes []string
}

// scoped is ctx with the token that saved the revision instead of this caller's.
func (rev draftRuleRevision) scoped(ctx context.Context) context.Context {
	if rev.tokenScopes == nil {
		return context.WithValue(ctx, ctxTokenScopes, nil)
	}
	set := stringSet{}
	for _, scope := range rev.tokenScopes {
		set[scope] = struct{}{}
	}
	return context.WithValue(ctx, ctxTokenScopes, set)
}

func (h *PageHandler) draftRuleRevisions(ctx context.Context, pageID string, revision int64) ([]draftRuleRevision, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT revision, COALESCE(actor_user_id, ''), COALESCE(actor_json, ''), spec_json FROM page_project_revisions
		 WHERE page_id = ? AND revision <= ? ORDER BY revision`, pageID, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []draftRuleRevision
	for rows.Next() {
		var rev draftRuleRevision
		var actorJSON, specJSON string
		if err := rows.Scan(&rev.number, &rev.userID, &actorJSON, &specJSON); err != nil {
			return nil, err
		}
		var actor struct {
			TokenScopes []string `json:"token_scopes"`
		}
		if actorJSON != "" {
			if err := json.Unmarshal([]byte(actorJSON), &actor); err != nil {
				return nil, fmt.Errorf("decode author of draft revision %d: %w", rev.number, err)
			}
		}
		rev.tokenScopes = actor.TokenScopes
		var doc pages.Document
		if specJSON != "" && json.Unmarshal([]byte(specJSON), &doc) == nil {
			rev.rules, rev.panels, rev.decoded = pageRulesOf(&doc), pagePanelIDs(&doc), true
		}
		out = append(out, rev)
	}
	return out, rows.Err()
}
